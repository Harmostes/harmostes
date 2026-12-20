package wiki

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// Violation kinds the structural gate reports. The gate's contract is
// graph integrity (the store IS the knowledge graph): a page that links
// nowhere, a page nothing reaches, a page the catalog forgot, a frontmatter
// the ontology rejects, and — the store-validate half — a snapshot the
// store does not reflect.
const (
	// ViolationDeadLink: a page link resolves to no page.
	ViolationDeadLink = "dead-link"
	// ViolationOrphan: a page with no inbound link from another page.
	ViolationOrphan = "orphan"
	// ViolationUncatalogued: a page no catalog page lists (only when the
	// wiki has a catalog).
	ViolationUncatalogued = "uncatalogued"
	// ViolationTypeMismatch: the frontmatter type disagrees with the
	// ontology directory the page lives in.
	ViolationTypeMismatch = "type-mismatch"
	// ViolationFrontmatter: the page's frontmatter block did not parse.
	ViolationFrontmatter = "frontmatter"
	// ViolationMissingEntity: the snapshot's page has no entity in the
	// scope (the store does not reflect the imported wiki).
	ViolationMissingEntity = "missing-entity"
	// ViolationForeignRepo: the scope's entity carries a different
	// ingested_repo than the repo being validated (slug-fold collision).
	ViolationForeignRepo = "foreign-repo"
	// ViolationStoreDrift: the store's structural edges for a page differ
	// from the snapshot's (a missing or stale relation row).
	ViolationStoreDrift = "store-drift"
	// ViolationStaleEntity: a wiki entity exists in the scope that no
	// snapshot page accounts for — a deleted or renamed page's ghost
	// (kept only when facts still reference it; the importer prunes
	// fact-less ghosts on re-import).
	ViolationStaleEntity = "stale-entity"
)

// Violation is one finding. Deterministic and ordered (by page, then kind,
// then detail) so the gate's feedback text is stable across runs.
type Violation struct {
	Kind   string
	PageID string
	Detail string
}

func (v Violation) String() string {
	if v.PageID == "" {
		return fmt.Sprintf("%s: %s", v.Kind, v.Detail)
	}
	if v.Detail == "" {
		return fmt.Sprintf("%s: %s", v.Kind, v.PageID)
	}
	return fmt.Sprintf("%s: %s: %s", v.Kind, v.PageID, v.Detail)
}

// Report is the validation's outcome: the violation list plus the counts
// the gate surfaces as node outputs.
type Report struct {
	Pages         int
	DeadLinks     int
	Orphans       int
	Uncatalogued  int
	StoreDrift    int
	StaleEntities int
	Violations    []Violation
}

// Green reports whether the graph passed: zero violations.
func (r Report) Green() bool { return len(r.Violations) == 0 }

// Validate runs the graph-grounded wiki gate over ONE snapshot and its
// scope: page-claim resolution (dead links), reachability (orphans),
// catalog coverage (uncatalogued), ontology fit (type-mismatch,
// frontmatter), and store consistency (missing-entity, foreign-repo,
// store-drift — the store must hold exactly what the snapshot says).
//
// It is the deterministic counterpart of the retired llm-wiki health
// lint: the wiki's KNOWLEDGE integrity (nodes/edges/catalog), not its
// formatting (markdownlint and friends stay in the wiki repo's own CI).
//
// st is required: the gate exists to verify the STORE, and a validation
// without a store would be a formatting lint by another name.
func Validate(ctx context.Context, st *store.ScopeStore, snap *Snapshot, repo string) (Report, error) {
	if st == nil {
		return Report{}, errors.New("wiki: validate requires the scope store — the gate verifies the graph, not just the checkout")
	}
	if snap == nil {
		return Report{}, errors.New("wiki: validate requires a parsed snapshot")
	}
	if repo == "" {
		return Report{}, errors.New("wiki: validate requires the canonical repo identity")
	}
	rep := Report{Pages: len(snap.Pages)}

	// Inbound reachability + catalog coverage over the resolved graph.
	inbound := map[string]int{}
	catalogued := map[string]bool{}
	catalogs := snap.CatalogPages()
	hasCatalog := len(catalogs) > 0
	for i := range snap.Pages {
		p := &snap.Pages[i]
		for _, l := range p.Links {
			if l.TargetID == "" {
				continue
			}
			if l.TargetID != p.ID {
				inbound[l.TargetID]++
			}
			if p.Catalog {
				catalogued[l.TargetID] = true
			}
		}
	}

	typeDir := map[string]string{
		"entity": "entities", "concept": "concepts", "guide": "guides", "reference": "reference",
	}
	ontologyDirs := map[string]bool{"entities": true, "concepts": true, "guides": true, "reference": true}

	for i := range snap.Pages {
		p := &snap.Pages[i]
		if p.FrontmatterErr != "" {
			rep.Violations = append(rep.Violations, Violation{
				Kind: ViolationFrontmatter, PageID: p.ID, Detail: p.FrontmatterErr,
			})
		}
		if dir, ok := typeDir[p.Kind]; ok {
			if actual := pathDir(p.Path); ontologyDirs[actual] && actual != dir {
				rep.Violations = append(rep.Violations, Violation{
					Kind: ViolationTypeMismatch, PageID: p.ID,
					Detail: fmt.Sprintf("type=%s belongs in %s/ but the page is in %s/", p.Kind, dir, actual),
				})
			}
		}
		for _, l := range p.Links {
			if l.TargetID == "" {
				rep.DeadLinks++
				rep.Violations = append(rep.Violations, Violation{
					Kind: ViolationDeadLink, PageID: p.ID,
					Detail: fmt.Sprintf("%s link %q resolves to no page", l.Kind, l.Raw),
				})
			}
		}
		if !p.Catalog && inbound[p.ID] == 0 {
			rep.Orphans++
			rep.Violations = append(rep.Violations, Violation{
				Kind: ViolationOrphan, PageID: p.ID,
				Detail: "no inbound link from any page",
			})
		}
		if hasCatalog && !p.Catalog && !catalogued[p.ID] {
			rep.Uncatalogued++
			rep.Violations = append(rep.Violations, Violation{
				Kind: ViolationUncatalogued, PageID: p.ID,
				Detail: "no catalog page lists this page",
			})
		}

		// Store consistency: the scope must reflect this page exactly.
		ent, err := st.Entity(ctx, p.ID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				rep.StoreDrift++
				rep.Violations = append(rep.Violations, Violation{
					Kind: ViolationMissingEntity, PageID: p.ID,
					Detail: fmt.Sprintf("no entity in scope %s (import did not land here, or the scope is another repo's)", ScopeFor(repo)),
				})
				continue
			}
			return Report{}, fmt.Errorf("wiki: validate entity %s: %w", p.ID, err)
		}
		if got := ent.Attributes[AttrIngestedRepo]; got != repo {
			rep.Violations = append(rep.Violations, Violation{
				Kind: ViolationForeignRepo, PageID: p.ID,
				Detail: fmt.Sprintf("scope entity carries ingested_repo=%q, want %q", got, repo),
			})
		}
		if got := ent.Attributes[AttrPath]; got != p.Path {
			rep.StoreDrift++
			rep.Violations = append(rep.Violations, Violation{
				Kind: ViolationStoreDrift, PageID: p.ID,
				Detail: fmt.Sprintf("path attribute %q != checkout path %q", got, p.Path),
			})
		}

		rows, err := st.RelationsFrom(ctx, p.ID)
		if err != nil {
			return Report{}, fmt.Errorf("wiki: validate relations of %s: %w", p.ID, err)
		}
		gotEdges := map[string]bool{}
		for _, r := range rows {
			if !isStructuralKind(r.Kind) {
				continue
			}
			gotEdges[r.Kind+"\x00"+r.ToID] = true
		}
		wantEdges := map[string]bool{}
		for _, l := range p.Links {
			if l.TargetID != "" {
				wantEdges[l.Kind+"\x00"+l.TargetID] = true
			}
		}
		for e := range wantEdges {
			if !gotEdges[e] {
				rep.StoreDrift++
				rep.Violations = append(rep.Violations, Violation{
					Kind: ViolationStoreDrift, PageID: p.ID,
					Detail: "snapshot edge missing from the store: " + strings.ReplaceAll(e, "\x00", "→"),
				})
			}
		}
		for e := range gotEdges {
			if !wantEdges[e] {
				rep.StoreDrift++
				rep.Violations = append(rep.Violations, Violation{
					Kind: ViolationStoreDrift, PageID: p.ID,
					Detail: "stale store edge not in the snapshot: " + strings.ReplaceAll(e, "\x00", "→"),
				})
			}
		}
	}

	// Store→snapshot direction: a wiki entity in the scope that no
	// snapshot page accounts for is a ghost — a deleted or renamed page
	// that did not leave the graph (the importer prunes fact-less ghosts;
	// a fact-bearing one stays and is reported here, because facts are
	// never deleted — ADR-0028 §5.2).
	scopeEntities, err := st.EntitiesWithAttribute(ctx, AttrIngestedRepo)
	if err != nil {
		return Report{}, fmt.Errorf("wiki: validate entity inventory: %w", err)
	}
	for _, e := range scopeEntities {
		if _, ok := snap.Page(e.ID); ok {
			continue
		}
		rep.StaleEntities++
		rep.Violations = append(rep.Violations, Violation{
			Kind: ViolationStaleEntity, PageID: e.ID,
			Detail: fmt.Sprintf("in the scope (path %q) but not in the snapshot — a deleted/renamed page's ghost (fact-bearing ghosts cannot be pruned; retract their facts)", e.Attributes[AttrPath]),
		})
	}

	sort.SliceStable(rep.Violations, func(i, j int) bool {
		a, b := rep.Violations[i], rep.Violations[j]
		if a.PageID != b.PageID {
			return a.PageID < b.PageID
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Detail < b.Detail
	})
	return rep, nil
}

func isStructuralKind(k string) bool {
	for _, s := range StructuralKinds {
		if s == k {
			return true
		}
	}
	return false
}

// pathDir returns the page's parent directory name (the ontology directory
// in the typed layout, "" at the root).
func pathDir(p string) string {
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return ""
	}
	seg := p[:i]
	if j := strings.LastIndex(seg, "/"); j >= 0 {
		seg = seg[j+1:]
	}
	return seg
}
