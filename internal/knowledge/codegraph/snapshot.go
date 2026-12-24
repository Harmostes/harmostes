// Package codegraph imports enola snapshot artifacts into the Knowledge
// Store (KS-5, ADR-0028 §4): the per-SHA structural graph of a repository,
// produced deterministically by enola and read here through the snapshot
// contract — nothing else. enola is consumed as a SUBPROCESS writing files;
// no Go dependency exists (all of enola's snapshot machinery is internal/
// packages), and the format's own docs are the contract for external
// consumers: docs/schema/{README,facts,receipt}.md in enola-labs/enola.
//
// The contract's versioning discipline is ported verbatim: receipt.json
// carries format_version; additive fields and new vocabulary values do not
// bump it; a consumer must REFUSE unsupported versions and treat a missing
// or zero version as unknown, not as v0. Receipt-based completeness rides
// output_hashes: enola publishes by renaming each artifact into place,
// receipt.json LAST, so a snapshot whose facts.jsonl does not hash to the
// receipt's recorded value is mid-publish or a stale copy — never ingest.
package codegraph

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ArtifactFormatVersion is the only snapshot generation this package reads
// (enola v0.4.10+ stamp it; internal/facts/model.go in enola pins the
// writer side with the same discipline). A bump ships in an enola major
// release — refusing unknown generations is the whole point: a silent
// misread of a changed format is a corrupted graph that still looks green.
const ArtifactFormatVersion = 1

// Receipt is the provenance sidecar enola writes LAST into a snapshot dir.
// Only the fields this importer enforces or stamps are decoded — the schema
// is additive (unknown fields are ignored by construction), which is
// exactly the tolerance the v1 contract grants consumers.
type Receipt struct {
	SnapshotID    string `json:"snapshot_id"`
	FormatVersion *int   `json:"format_version"` // pointer: ABSENT ≠ zero (absent = unknown generation)
	EnolaVersion  string `json:"enola_version"`
	GeneratedAt   string `json:"generated_at"`
	Git           struct {
		Commit string `json:"commit"`
	} `json:"git"`
	Quality struct {
		ParseErrors int `json:"parse_errors"` // surfaced, never a rejection (schema: signals, not thresholds)
		FilesSeen   int `json:"files_seen"`
	} `json:"quality"`
	OutputHashes map[string]string `json:"output_hashes"`
}

// Relation is one edge in a fact's relations[]: kind names the edge, target
// names the peer fact, target_id pins it to the peer's 128-bit identity.
// Props carries every OTHER scalar wire field (additive v1 vocabulary —
// e.g. enola's `target_origin: "stdlib"` on an external call): the
// importer flattens them into the relation's attributes so edge evidence
// reaches the read surface (#1135).
type Relation struct {
	Kind     string         `json:"kind"`
	Target   string         `json:"target"`
	TargetID string         `json:"target_id"`
	Props    map[string]any `json:"-"`
}

// UnmarshalJSON decodes the documented fields and keeps the remaining
// wire fields in Props. Unknown fields are tolerated by the v1 contract
// (additive vocabulary); non-scalar extras are flattened best-effort by
// scalarPropsMap at import.
func (r *Relation) UnmarshalJSON(b []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	// Documented fields are strict: a present-but-wrong-typed value is
	// a malformed edge, never a silently empty string that later looks
	// like the old-wire-format gap (the loader refuses malformed input).
	for key, dst := range map[string]*string{"kind": &r.Kind, "target": &r.Target, "target_id": &r.TargetID} {
		v, ok := raw[key]
		if !ok {
			continue
		}
		if v == nil {
			// Keep the wire contract's prior tolerance of an explicit
			// null (plain encoding/json left the string zero).
			delete(raw, key)
			continue
		}
		sv, ok := v.(string)
		if !ok {
			return fmt.Errorf("codegraph: relation field %q: want string, got %T", key, v)
		}
		*dst = sv
		delete(raw, key)
	}
	if len(raw) > 0 {
		r.Props = raw
	}
	return nil
}

// MatchedRoute is one entry of a client route fact's matched_routes prop —
// the cluster-mode cross-repo link (frontend call ↔ backend route), each
// pointing at the server route's fact id.
type MatchedRoute struct {
	ID         string `json:"id"`
	Method     string `json:"method"`
	Name       string `json:"name"`
	Repo       string `json:"repo"`
	File       string `json:"file"`
	Confidence string `json:"confidence"`
}

// Fact is one facts.jsonl row. Wire tolerance: unknown kinds, relation
// kinds, props and fields are accepted (additive vocabulary within v1) —
// only the documented structural fields are interpreted.
type Fact struct {
	Kind         string         `json:"kind"`
	Name         string         `json:"name"`
	File         string         `json:"file"`
	Line         int            `json:"line"`
	EndLine      int            `json:"end_line"`
	Repo         string         `json:"repo"`
	RepoPrefixed bool           `json:"repo_prefixed"`
	ID           string         `json:"id"`
	Props        map[string]any `json:"props"`
	Relations    []Relation     `json:"relations"`
}

// Snapshot is a validated snapshot dir: the receipt, the parsed facts, and
// the facts file's SHA-256 (== receipt.output_hashes["facts.jsonl"]).
type Snapshot struct {
	Receipt  Receipt
	Facts    []Fact
	FactsSHA string
}

// LoadSnapshotDir reads and validates a snapshot dir per the contract:
// receipt first (it is written last — its presence means the publish is
// whole), format_version gate, output_hashes verification, then the facts.
// Any refusal is a hard error naming the violated clause; a partial read
// never returns.
func LoadSnapshotDir(dir string) (*Snapshot, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "receipt.json"))
	if err != nil {
		return nil, fmt.Errorf("codegraph: receipt.json unreadable (missing receipt = mid-publish or not a snapshot dir): %w", err)
	}
	var rc Receipt
	if err := json.Unmarshal(raw, &rc); err != nil {
		return nil, fmt.Errorf("codegraph: receipt.json unparseable — refusing over an unknown-format dir: %w", err)
	}
	switch {
	case rc.FormatVersion == nil:
		return nil, fmt.Errorf("codegraph: receipt carries no format_version — unknown generation, not v0 (refusing)")
	case *rc.FormatVersion != ArtifactFormatVersion:
		return nil, fmt.Errorf("codegraph: snapshot format_version %d unsupported — this reader speaks v%d (refusing unknown generations)", *rc.FormatVersion, ArtifactFormatVersion)
	case rc.SnapshotID == "":
		return nil, fmt.Errorf("codegraph: receipt carries no snapshot_id — cannot key the import")
	}

	want, ok := rc.OutputHashes["facts.jsonl"]
	if !ok || want == "" {
		return nil, fmt.Errorf("codegraph: receipt output_hashes does not cover facts.jsonl — incomplete publish")
	}
	// The contract's hash encoding is "sha256:<hex>" — parse it strictly;
	// a bare-hex value is a malformed receipt, not a dialect to tolerate.
	const hashPrefix = "sha256:"
	if !strings.HasPrefix(want, hashPrefix) {
		return nil, fmt.Errorf("codegraph: receipt output_hashes[facts.jsonl] %q is not a sha256-prefixed hash — malformed receipt", want)
	}
	want = strings.TrimPrefix(want, hashPrefix)
	factsRaw, err := os.ReadFile(filepath.Join(dir, "facts.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("codegraph: facts.jsonl unreadable: %w", err)
	}
	sum := sha256.Sum256(factsRaw)
	got := hex.EncodeToString(sum[:])
	if got != want {
		return nil, fmt.Errorf("codegraph: facts.jsonl hash %s ≠ receipt output_hashes %s — mid-publish or stale copy, never ingest", got, want)
	}

	facts, err := parseFacts(factsRaw)
	if err != nil {
		return nil, err
	}
	return &Snapshot{Receipt: rc, Facts: facts, FactsSHA: got}, nil
}

// parseFacts decodes facts.jsonl one JSON object per line. A malformed line
// is a hard refusal: enola writes byte-stable JSONL (its determinism
// contract), so a corrupt line means a damaged snapshot, not a dialect.
func parseFacts(raw []byte) ([]Fact, error) {
	var facts []Fact
	for i, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if line == "" {
			continue
		}
		var f Fact
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			return nil, fmt.Errorf("codegraph: facts.jsonl line %d malformed: %w", i+1, err)
		}
		facts = append(facts, f)
	}
	return facts, nil
}

// FactID computes a fact's 128-bit identity per enola's documented scheme
// (internal/facts/id.go, mirrored verbatim): sha256(repo \0 kind \0 name \0
// file), truncated to 128 bits, 32 lowercase hex — the file being the
// REPO-RELATIVE path: a cluster snapshot prefixes file paths for display
// (repo_prefixed), but the id hashes the unprefixed path so a declaration
// keeps one identity across single-repo and cluster snapshots. Positions
// are excluded by design (an id survives code moving down a file). Used for
// facts whose writer predated id emission; ids present on the wire are
// always preferred (the writer's word beats our re-derivation).
func FactID(repo, kind, name, file string) string {
	h := sha256.New()
	// NUL BETWEEN fields (enola id.go: so ("a","b") cannot hash as ("ab","")
	// — and none after the last: the byte stream is repo\0kind\0name\0file).
	h.Write([]byte(repo))
	h.Write([]byte{0})
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write([]byte(name))
	h.Write([]byte{0})
	h.Write([]byte(file))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// identityFile mirrors enola's Fact.IdentityFile: strip the repo prefix
// only when the repo_prefixed FLAG says it is one — repo beta can hold a
// directory beta, so a prefix match alone is not proof.
func identityFile(repo, file string, prefixed bool) string {
	if prefixed && len(file) > len(repo) && file[:len(repo)] == repo && file[len(repo)] == '/' {
		return file[len(repo)+1:]
	}
	return file
}

// matchedRoutesOf extracts the cluster-mode cross-repo links from a fact's
// props: matched_routes entries carrying the server route's fact id. The
// prop is data, not a guess — only entries WITH an id materialize.
func matchedRoutesOf(f Fact) []MatchedRoute {
	raw, ok := f.Props["matched_routes"]
	if !ok {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var routes []MatchedRoute
	if err := json.Unmarshal(b, &routes); err != nil {
		return nil
	}
	return routes
}

// ScalarProps flattens a fact's props into entity attributes: scalars pass
// through, composites are kept as compact JSON (attributes are
// map[string]string — nothing is dropped, nothing is interpreted).
func ScalarProps(f Fact) map[string]string { return scalarPropsMap(f.Props) }

// scalarPropsMap stringifies one props map: strings verbatim, numbers and
// bools canonical, everything else JSON (the attribute store is
// string-valued). Deterministic — same input, same map.
func scalarPropsMap(props map[string]any) map[string]string {
	out := make(map[string]string, len(props))
	for k, v := range props {
		switch t := v.(type) {
		case string:
			out[k] = t
		case float64:
			out[k] = strings.TrimSuffix(strings.TrimSuffix(fmt.Sprintf("%f", t), "0"), ".")
		case bool:
			if t {
				out[k] = "true"
			} else {
				out[k] = "false"
			}
		default:
			b, err := json.Marshal(v)
			if err != nil {
				continue
			}
			out[k] = string(bytes.TrimSpace(b))
		}
	}
	return out
}
