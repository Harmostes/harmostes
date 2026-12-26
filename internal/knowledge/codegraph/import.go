package codegraph

import (
	"context"
	"fmt"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/scope"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// ScopeFor derives the store scope for one snapshot: "codegraph-" + the
// repo's slug + "-" + the first 12 hex of the source SHA. Deterministic and
// grammar-safe: slashes fold to "-", case folds to lower, anything outside
// [a-z0-9-] folds to "-", over-long slugs truncate on the RIGHT (the
// prefix carries the disambiguating weight; the short SHA suffix is what
// separates snapshots of the same repo). Collisions remain possible in
// theory (two 40-hex SHAs sharing a 12-hex prefix of one repo); the receipt
// stamped on every row makes any such join visible instead of silent.
//
// The folding itself lives in internal/knowledge/scope (one identity
// grammar, every Knowledge Scope consumer delegates to it).
func ScopeFor(repo, sha string) string {
	slug := scope.Slug(repo)
	short := scope.ShortSHA(sha)
	name := "codegraph-" + slug + "-" + short
	if len(name) > scope.MaxLen {
		keep := scope.MaxLen - len("codegraph--"+short)
		name = "codegraph-" + slug[:keep] + "-" + short
	}
	if !scope.Valid(name) {
		// Unreachable by construction (slug folding produces only [a-z0-9-]);
		// guarded so a grammar change upstream fails HERE, loudly.
		panic(fmt.Sprintf("codegraph: generated scope %q violates the store scope grammar", name))
	}
	return name
}

// SlugFor is the repo's scope-slug folding — exported so the READ side
// (ops.GraphQuery's available-revisions listing) derives the same prefix
// the WRITE side (ScopeFor) does. One folding, both directions.
func SlugFor(repo string) string { return scope.Slug(repo) }

// ShortSHA is the revision identity — exported so the READ side
// (ops.GraphQuery's pin normalization) folds a caller pin EXACTLY as the
// write side folds the receipt's commit. Garbage folds to "nosha" here —
// callers that validate pins must reject before calling (the executor
// refuses commitless receipts, the query layer refuses sub-7 pins).
func ShortSHA(sha string) string { return scope.ShortSHA(sha) }

// Stats is the import's surfacing: what landed, and what the contract says
// to surface rather than reject (quality.parse_errors; relations whose
// wire record predates target_id emission — the EDGE is lost, the entities
// are not, and the count makes the loss visible instead of silent).
type Stats struct {
	Entities      int
	Relations     int
	MatchedRoutes int
	// SkippedNoTarget counts edges whose wire record carries no target_id
	// at all — the pre-id-emission FORMAT gap (the edge is lost, the
	// entities are not).
	SkippedNoTarget int
	// SkippedOutOfSnapshot counts edges whose target_id names an entity
	// OUTSIDE this snapshot — the SCOPE gap (a cluster-mode cross-repo
	// matched-route, or a relation into a repo this single-repo snapshot
	// does not index). Distinct from the format gap: the id is valid, the
	// peer is simply not here. Since #1135 these edges are PARKED in
	// pending_relations instead of dropped; the count is the parked-this-
	// import number.
	SkippedOutOfSnapshot int
	// Promoted counts parked edges that became real relations during this
	// import (their target arrived with it). Always 0 for the current
	// per-SHA codegraph scope — a re-import is the same snapshot, so its
	// present set is identical (#1156); the forward seam fires only once a
	// writer lands a second snapshot into one scope. Do not read 0 as
	// "nothing was promotable".
	Promoted    int
	ParseErrors int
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
	// One transaction for the whole graph (ApplyBatch): per-row commits
	// cost a fsync each on the scope's network filesystem — the first live
	// import (443 entities + edges) never finished inside its 12m node bound.
	entities := make([]model.EntityWrite, 0, len(snap.Facts))
	// present is the snapshot's own entity-id set: an edge (relations[] or
	// cluster-matched_routes) whose target is OUTSIDE it dangles the
	// relations FK — in single-repo mode (the normal code-graph case, a
	// cluster link's peer repo is not in the snapshot) that is expected,
	// so the edge is SKIPPED and surfaced in SkippedOutOfSnapshot, never
	// allowed to fail the import (ApplyBatch would roll every entity
	// back over one cross-repo id).
	present := make(map[string]bool, len(snap.Facts))
	for i := range snap.Facts {
		f := &snap.Facts[i]
		id := f.ID
		if id == "" {
			id = FactID(f.Repo, f.Kind, f.Name, identityFile(f.Repo, f.File, f.RepoPrefixed))
		}
		present[id] = true
	}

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
		// Generated/ambient classification (the `generated:` search
		// filter, search damping): ONE deterministic flag computed at
		// import, so every reader shares the same truth. Path patterns
		// live in IsGeneratedPath; enola's `synthetic` prop marks
		// cluster-mode synthetic entities as ambient too.
		if attrs["synthetic"] != "" || IsGeneratedPath(f.File) {
			attrs["generated"] = "true"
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
		if snap.Receipt.Git.Commit != "" {
			// The full commit the scope was built from: the scope NAME folds
			// the 12-hex ShortSHA, so without this stamp graph_status could
			// only echo the pin, never the revision it names.
			attrs["revision"] = snap.Receipt.Git.Commit
		}
		entities = append(entities, model.EntityWrite{
			ID:         id,
			Kind:       f.Kind,
			Name:       f.Name,
			Attributes: attrs,
			Provenance: prov,
		})
	}
	var relations []model.RelationWrite
	// parked: edges whose target is outside this snapshot — written to
	// pending_relations after the batch instead of dropped (#1135).
	var parked []model.RelationWrite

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
			// Wire extras (additive v1 relation fields, e.g. target_origin)
			// travel as edge attributes — never invented, only passed through.
			for k, v := range scalarPropsMap(rel.Props) {
				relAttrs[k] = v
			}
			rw := model.RelationWrite{
				FromID:     id,
				ToID:       rel.TargetID,
				Kind:       rel.Kind,
				Attributes: relAttrs,
				Provenance: prov,
			}
			if !present[rel.TargetID] {
				// PARK, don't drop: the edge is remembered (and reported by
				// the unresolved surface) instead of vanishing.
				stats.SkippedOutOfSnapshot++
				parked = append(parked, rw)
				continue
			}
			relations = append(relations, rw)
			stats.Relations++
		}

		for _, mr := range matchedRoutesOf(*f) {
			if mr.ID == "" {
				stats.SkippedNoTarget++
				continue
			}
			rw := model.RelationWrite{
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
			}
			if !present[mr.ID] {
				// Cluster link whose peer repo is not in this snapshot:
				// parked, reported (unresolved), never dropped.
				stats.SkippedOutOfSnapshot++
				parked = append(parked, rw)
				continue
			}
			relations = append(relations, rw)
			stats.MatchedRoutes++
		}
	}
	if err := st.ApplyBatch(ctx, entities, relations); err != nil {
		return stats, fmt.Errorf("codegraph: apply import batch: %w", err)
	}
	if err := st.AddPendingRelations(ctx, parked); err != nil {
		return stats, fmt.Errorf("codegraph: park unresolved relations: %w", err)
	}
	// Promotion runs every import: parked edges whose target this import
	// brought into the scope become real relations (the target arrived in
	// a later snapshot of the same scope).
	promoted, err := st.PromotePendingRelations(ctx)
	if err != nil {
		return stats, fmt.Errorf("codegraph: promote pending relations: %w", err)
	}
	stats.Promoted = promoted
	stats.Entities = len(entities)
	return stats, nil
}
