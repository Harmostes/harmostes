package codegraph

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// scopeNameRX mirrors the store's grammar (store.go): one SQLite file per
// scope, so the name must be a safe filename component. Keep the two in
// agreement — the store validates again at Open (defense in depth, not
// drift: this copy exists so ScopeFor can TRUNCATE within the grammar
// deterministically instead of letting Open reject a generated name).
var scopeNameRX = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// maxScopeLen is the store grammar's total length budget (63 chars: the
// leading letter + 62).
const maxScopeLen = 63

// ScopeFor derives the store scope for one snapshot: "codegraph-" + the
// repo's slug + "-" + the first 12 hex of the source SHA. Deterministic and
// grammar-safe: slashes fold to "-", case folds to lower, anything outside
// [a-z0-9-] folds to "-", over-long slugs truncate on the RIGHT (the
// prefix carries the disambiguating weight; the short SHA suffix is what
// separates snapshots of the same repo). Collisions remain possible in
// theory (two 40-hex SHAs sharing a 12-hex prefix of one repo); the receipt
// stamped on every row makes any such join visible instead of silent.
func ScopeFor(repo, sha string) string {
	slug := repoSlug(repo)
	short := shaShort(sha)
	name := "codegraph-" + slug + "-" + short
	if len(name) > maxScopeLen {
		keep := maxScopeLen - len("codegraph--"+short)
		name = "codegraph-" + slug[:keep] + "-" + short
	}
	if !scopeNameRX.MatchString(name) {
		// Unreachable by construction (slug folding produces only [a-z0-9-]);
		// guarded so a grammar change upstream fails HERE, loudly.
		panic(fmt.Sprintf("codegraph: generated scope %q violates the store scope grammar", name))
	}
	return name
}

// SlugFor is the repo's scope-slug folding (lowercase, non-[a-z0-9] →
// '-', truncated to the scope grammar) — exported so the READ side
// (ops.GraphQuery's available-revisions listing) derives the same prefix
// the WRITE side (ScopeFor) does. One folding, both directions.
func SlugFor(repo string) string { return repoSlug(repo) }

func repoSlug(repo string) string {
	s := strings.ToLower(repo)
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		default:
			return '-'
		}
	}, s)
	s = strings.Trim(s, "-")
	if s == "" {
		return "repo"
	}
	// No double hyphens: the grammar allows them, but compactness keeps
	// more of the slug inside the 63-char budget.
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '-' }), "-")
}

// ShortSHA is the revision identity: hex chars only, truncated to 12 —
// the scope key's suffix. Exported so the READ side (ops.GraphQuery's
// pin normalization) folds a caller pin EXACTLY as the write side folds
// the receipt's commit; two identity functions is how scopes stop
// matching. Garbage folds to "nosha" here — callers that validate pins
// must reject before calling (the executor refuses commitless receipts,
// the query layer refuses sub-7 pins).
func ShortSHA(sha string) string { return shaShort(sha) }

func shaShort(sha string) string {
	s := strings.ToLower(sha)
	s = strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			return r
		}
		return -1
	}, s)
	if len(s) > 12 {
		s = s[:12]
	}
	if s == "" {
		s = "nosha"
	}
	return s
}

// Stats is the import's surfacing: what landed, and what the contract says
// to surface rather than reject (quality.parse_errors; relations whose
// wire record predates target_id emission — the EDGE is lost, the entities
// are not, and the count makes the loss visible instead of silent).
type Stats struct {
	Entities        int
	Relations       int
	MatchedRoutes   int
	SkippedNoTarget int
	ParseErrors     int
}

// Import writes one snapshot into one scope store: entities from facts
// (props flattened to attributes), relations from relations[] entries that
// carry target_id, cluster-mode links from matched_routes props. The
// receipt's provenance is stamped on every row: the import's lineage is
// the snapshot, and the snapshot's lineage is the receipt (snapshot_id,
// git commit, enola version, facts hash).
//
// prov carries the CALLING node's identity — Attempt and Node are required
// and verified non-empty (the kernel-wide evidence-chain convention: every
// store mutation names the attempt and node that produced it, so
// MutationsFor can join the row back to its Attempt's envelope). InputSHA,
// Revision and At are OVERWRITTEN from the snapshot — data lineage is the
// receipt's, not the caller's; a caller cannot claim a different facts
// hash than the one it just verified.
//
// Facts are NOT written: a code snapshot is deterministic per SHA — same
// input, same graph, no ambiguity — so there is no conflict class to
// adjudicate. Props travel as entity attributes; if a later WP needs
// predicate-shaped code knowledge, it adds facts with its own vocabulary.
//
// repo is the CANONICAL ingested identity (the executor's config.repo),
// stamped as `ingested_repo` on every entity. The scope NAME folds it
// (SlugFor), and folds collide — `my/org-widgets` and `my-org/widgets`
// derive the same scope — so the readable graph needs the UNFOLDED
// identity for the query layer to verify against; without it, a
// slug-collision query would serve another repo's graph with provenance
// reading as satisfied. Fact-level `repo` attributes are enola's
// multi-repo labels, deliberately separate.
func Import(ctx context.Context, st *store.ScopeStore, snap *Snapshot, prov model.Provenance, repo string) (Stats, error) {
	if prov.Attempt == "" || prov.Node == "" {
		return Stats{}, fmt.Errorf("codegraph: import provenance requires the calling attempt and node (evidence-chain convention) — got attempt=%q node=%q", prov.Attempt, prov.Node)
	}
	if repo == "" {
		return Stats{}, fmt.Errorf("codegraph: import requires the canonical repo identity — the scope name folds it, and folds collide; the unfolded identity is what the query layer verifies against")
	}
	provAt, err := time.Parse(time.RFC3339, snap.Receipt.GeneratedAt)
	if err != nil {
		return Stats{}, fmt.Errorf("codegraph: receipt generated_at %q unparseable — the receipt is machine-written RFC3339, refusing: %w", snap.Receipt.GeneratedAt, err)
	}
	prov.InputSHA = snap.FactsSHA
	prov.Revision = snap.Receipt.Git.Commit
	prov.At = provAt
	var stats Stats
	stats.ParseErrors = snap.Receipt.Quality.ParseErrors

	for i := range snap.Facts {
		f := &snap.Facts[i]
		id := f.ID
		if id == "" {
			// Pre-id-emission v1 writers: the documented identity
			// derivation over the repo-relative path. Same input, same
			// id — the writer's contract.
			id = FactID(f.Repo, f.Kind, f.Name, identityFile(f.Repo, f.File, f.RepoPrefixed))
		}
		attrs := ScalarProps(*f)
		if f.File != "" {
			attrs["file"] = f.File
		}
		if f.Line > 0 {
			attrs["line"] = fmt.Sprintf("%d", f.Line)
		}
		if f.EndLine > 0 {
			attrs["end_line"] = fmt.Sprintf("%d", f.EndLine)
		}
		if f.Repo != "" {
			attrs["repo"] = f.Repo
		}
		attrs["snapshot_id"] = snap.Receipt.SnapshotID
		attrs["enola_version"] = snap.Receipt.EnolaVersion
		attrs["ingested_repo"] = repo
		if err := st.UpsertEntity(ctx, model.EntityWrite{
			ID:         id,
			Kind:       f.Kind,
			Name:       f.Name,
			Attributes: attrs,
			Provenance: prov,
		}); err != nil {
			return stats, fmt.Errorf("codegraph: upsert entity %s (%s): %w", id, f.Kind, err)
		}
		stats.Entities++
	}

	// Pass 2 — relations: the store enforces both endpoints (FK), and real
	// snapshots carry arbitrary fact order (a module may declare a target
	// the reader meets pages later). All entities exist after pass 1, so
	// edge insertion order cannot matter.
	for i := range snap.Facts {
		f := &snap.Facts[i]
		id := f.ID
		if id == "" {
			id = FactID(f.Repo, f.Kind, f.Name, identityFile(f.Repo, f.File, f.RepoPrefixed))
		}
		for _, rel := range f.Relations {
			if rel.TargetID == "" {
				stats.SkippedNoTarget++
				continue
			}
			relAttrs := map[string]string{"snapshot_id": snap.Receipt.SnapshotID}
			if rel.Target != "" {
				relAttrs["target"] = rel.Target
			}
			if err := st.UpsertRelation(ctx, model.RelationWrite{
				FromID:     id,
				ToID:       rel.TargetID,
				Kind:       rel.Kind,
				Attributes: relAttrs,
				Provenance: prov,
			}); err != nil {
				return stats, fmt.Errorf("codegraph: upsert relation %s -%s-> %s: %w", id, rel.Kind, rel.TargetID, err)
			}
			stats.Relations++
		}

		for _, mr := range matchedRoutesOf(*f) {
			if mr.ID == "" {
				stats.SkippedNoTarget++
				continue
			}
			if err := st.UpsertRelation(ctx, model.RelationWrite{
				FromID: id,
				ToID:   mr.ID,
				Kind:   "matched-route",
				Attributes: map[string]string{
					"snapshot_id": snap.Receipt.SnapshotID,
					"confidence":  mr.Confidence,
					"method":      mr.Method,
					"route":       mr.Name,
				},
				Provenance: prov,
			}); err != nil {
				return stats, fmt.Errorf("codegraph: upsert matched-route %s -> %s: %w", id, mr.ID, err)
			}
			stats.MatchedRoutes++
		}
	}
	return stats, nil
}
