package wiki

import (
	"context"
	"fmt"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/scope"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// Store attribute names the importer stamps on every page entity.
const (
	// AttrIngestedRepo is the unfolded repo identity (owner/name). The
	// scope NAME folds it (ScopeFor) and folds collide — the unfolded
	// identity is what the import guard and the validator verify against.
	AttrIngestedRepo = "ingested_repo"
	// AttrPath is the page's path relative to the checkout root.
	AttrPath = "path"
	// AttrCatalog marks a catalog page (index.md / Home.md / _Sidebar.md).
	AttrCatalog = "catalog"
)

// scopePrefix namespaces wiki scopes: "wiki-" + repo slug.
const scopePrefix = "wiki-"

// ScopeFor derives the store scope for one wiki repo: "wiki-" + the
// repo's slug, truncated to the scope grammar. Deterministic and
// grammar-safe (the folding lives in internal/knowledge/scope). The scope
// is repo-scoped (not revision-scoped like code graphs): the wiki is one
// living graph re-imported per push — the snapshot replaces, never
// appends.
func ScopeFor(repo string) string {
	slug := scope.Slug(repo)
	name := scopePrefix + slug
	if len(name) > scope.MaxLen {
		name = name[:scope.MaxLen]
	}
	if !scope.Valid(name) {
		// Unreachable by construction (slug folding produces only
		// [a-z0-9-]); guarded so a grammar change upstream fails HERE.
		panic(fmt.Sprintf("wiki: generated scope %q violates the store scope grammar", name))
	}
	return name
}

// Stats is the import's surfacing: what landed, and what the snapshot has
// that the store cannot hold (dead links — surfaced, not invented as
// entities).
type Stats struct {
	Pages      int
	Entities   int
	Relations  int
	Links      int
	SeeAlso    int
	Catalogues int
	DeadLinks  int
	Pruned     int
	// RemovedEntities counts ghost page entities (pages deleted or renamed
	// out of the wiki) pruned from the scope. StaleEntities counts the
	// ghosts KEPT because facts still reference them — facts are never
	// deleted (ADR-0028 §5.2); the gate surfaces those.
	RemovedEntities int
	StaleEntities   int
}

// Import writes one wiki snapshot into its repo's scope store:
// page → entity (frontmatter → attributes), resolved link → relation
// (body links `links`, See-Also `see-also`, catalog entries
// `catalogues`), and the structural graph is REPLACED — a snapshot that
// dropped a link must drop the edge, and a deleted or renamed page must
// leave the scope: edges not in the snapshot are pruned, and ghost page
// entities (carrying this identity, in the scope, not in the snapshot)
// are deleted — except those facts still reference: facts are never
// deleted (ADR-0028 §5.2), so a fact-bearing ghost stays and the gate
// reports it. Dead links never become edges (the store enforces both
// endpoints); they are surfaced as DeadLinks and reported by Validate.
//
// Ownership: the structural relation kinds (links/see-also/catalogues)
// belong to the wiki importer in a wiki scope — an edge of those kinds
// written by another node (knowledge-write) would be pruned at the next
// import (each prune is logged in the audit chain). Two concurrent
// imports on one scope serialize at SQLite's transaction level; the
// later writer wins and Validate surfaces any drift as store-drift.
//
// prov carries the CALLING node's identity — Attempt and Node are
// required, At is required (the store's mutation log timestamps with it).
// InputSHA is OVERWRITTEN from the snapshot digest — data lineage is the
// content's, not the caller's; a caller cannot claim a different content
// hash than the one it just parsed. Revision (the checkout's git SHA, if
// known) is preserved.
//
// repo is the CANONICAL ingested identity, stamped as `ingested_repo` on
// every page entity and verified against the scope before writing: a
// scope whose existing entities carry a FOREIGN ingested_repo was
// produced by another repo whose slug folded to the same name — merging
// two repos' graphs under one identity is corruption, so the import
// refuses with both identities named.
func Import(ctx context.Context, st *store.ScopeStore, snap *Snapshot, prov model.Provenance, repo string) (Stats, error) {
	if prov.Attempt == "" || prov.Node == "" {
		return Stats{}, fmt.Errorf("wiki: import provenance requires the calling attempt and node (evidence-chain convention) — got attempt=%q node=%q", prov.Attempt, prov.Node)
	}
	if repo == "" {
		return Stats{}, fmt.Errorf("wiki: import requires the canonical repo identity — the scope name folds it, and folds collide; the unfolded identity is what the scope is verified against")
	}
	if snap == nil || len(snap.Pages) == 0 {
		return Stats{}, fmt.Errorf("wiki: refusing an empty snapshot — an import of nothing is a failure, not a fact")
	}
	prov.InputSHA = snap.ContentSHA
	if err := prov.Validate(); err != nil {
		return Stats{}, fmt.Errorf("wiki: import provenance: %w", err)
	}

	// Identity guard: the scope must not already hold a different repo's
	// graph (slug-fold collision, same class KS-8 guards on the read side).
	existing, err := st.EntityAttributeValues(ctx, AttrIngestedRepo)
	if err != nil {
		return Stats{}, fmt.Errorf("wiki: scope identity probe: %w", err)
	}
	for _, other := range existing {
		if other != repo {
			return Stats{}, fmt.Errorf("wiki: scope %s already holds repo %q — refusing to merge %q into it (slug-fold collision: the scope name folds owner/name, the identity stamp is the unfolded truth)",
				ScopeFor(repo), other, repo)
		}
	}

	var stats Stats
	stats.Pages = len(snap.Pages)

	// Pass 1 — entities (links resolve against the full page set, so
	// every relation endpoint exists once the batch's entity half lands).
	entities := make([]model.EntityWrite, 0, len(snap.Pages))
	for i := range snap.Pages {
		p := &snap.Pages[i]
		attrs := make(map[string]string, len(p.Attributes)+3)
		for k, v := range p.Attributes {
			attrs[k] = v
		}
		attrs[AttrPath] = p.Path
		attrs[AttrIngestedRepo] = repo
		if p.Catalog {
			attrs[AttrCatalog] = "true"
		}
		entities = append(entities, model.EntityWrite{
			ID:          p.ID,
			Kind:        p.Kind,
			Name:        p.Name,
			Description: p.Description,
			Attributes:  attrs,
			Provenance:  prov,
		})
	}

	// Pass 2 — resolved links become relations; structural kinds are
	// collected per kind for the prune pass.
	keep := map[string]map[string]bool{}
	for _, k := range StructuralKinds {
		keep[k] = map[string]bool{}
	}
	var relations []model.RelationWrite
	for i := range snap.Pages {
		p := &snap.Pages[i]
		for _, l := range p.Links {
			switch l.Kind {
			case RelLinks:
				stats.Links++
			case RelSeeAlso:
				stats.SeeAlso++
			case RelCatalogues:
				stats.Catalogues++
			}
			if l.TargetID == "" {
				stats.DeadLinks++
				continue
			}
			keep[l.Kind][store.RelationKey(p.ID, l.TargetID)] = true
			relations = append(relations, model.RelationWrite{
				FromID:     p.ID,
				ToID:       l.TargetID,
				Kind:       l.Kind,
				Attributes: map[string]string{AttrIngestedRepo: repo},
				Provenance: prov,
			})
			stats.Relations++
		}
	}

	// One transaction for the whole page+edge set (ApplyBatch): per-row
	// commits cost a fsync each on the scope's network filesystem.
	if err := st.ApplyBatch(ctx, entities, relations); err != nil {
		return stats, fmt.Errorf("wiki: apply import batch: %w", err)
	}
	stats.Entities = len(entities)

	// Pass 3 — replace, don't append: edges of the structural kinds that
	// the snapshot no longer contains are pruned (a removed link must
	// leave the graph; the mutation log keeps the audit row).
	for _, k := range StructuralKinds {
		n, err := st.PruneRelations(ctx, k, keep[k], prov)
		if err != nil {
			return stats, fmt.Errorf("wiki: prune %s relations: %w", k, err)
		}
		stats.Pruned += n
	}

	// Pass 4 — the same replace contract for ENTITIES: a page deleted or
	// renamed out of the wiki must leave the scope, or it stays queryable
	// forever as a ghost (FTS, vectors, kind counts all inflated). A ghost
	// whose facts still reference it is NOT deleted — facts are never
	// deleted (ADR-0028 §5.2); it stays and the gate reports the stale
	// entity.
	present := make(map[string]bool, len(snap.Pages))
	for i := range snap.Pages {
		present[snap.Pages[i].ID] = true
	}
	scopeEntities, err := st.EntitiesWithAttribute(ctx, AttrIngestedRepo)
	if err != nil {
		return stats, fmt.Errorf("wiki: ghost entity pass: %w", err)
	}
	for _, e := range scopeEntities {
		if present[e.ID] {
			continue
		}
		facts, err := st.FactsFor(ctx, e.ID)
		if err != nil {
			return stats, fmt.Errorf("wiki: ghost entity %s facts: %w", e.ID, err)
		}
		if len(facts) > 0 {
			stats.StaleEntities++
			continue
		}
		if err := st.DeleteEntity(ctx, e.ID, prov); err != nil {
			return stats, fmt.Errorf("wiki: prune ghost entity %s: %w", e.ID, err)
		}
		stats.RemovedEntities++
	}
	return stats, nil
}
