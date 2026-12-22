package ui

// architecture.go — the architecture views (item 9, epic #1076): the UI
// renders code graphs FROM THE STORE, taking over from the retired
// Architecture.md/model.c4 rendering (ADR-0028 §4: "Architecture renders
// from the store in the UI"; ADR-0009 amendment). Same discipline as the
// KS-4 knowledge pages: every open is store.OpenReadOnly, per-row
// degradation, no store internal re-implemented.
//
// One deliberate difference from /knowledge: these pages list ONLY
// codegraph scopes — the wiki scopes have their own surface. A codegraph
// scope is not claimed as anyone's repo here (a browse UI makes no repo
// claim), so the ingested_repo stamp is DISPLAYED, not verified — the
// slug-collision verification guards query surfaces that answer repo+
// pin claims (ops.GraphQuery), not a listing that shows what exists.

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// codegraphScopePrefix — scopes the architecture views own. The importer
// (internal/knowledge/codegraph) derives every scope from this prefix;
// the UI matches it as a plain string, exactly like Scopes-based 404
// gates match names.
const codegraphScopePrefix = "codegraph-"

// archRepoRow is one code-graph scope on the landing table.
type archRepoRow struct {
	Name     string // full scope name (the href key)
	Repo     string // the stamped ingested identity ("" = pre-stamp legacy)
	Revision string // the revision suffix (the scope key's ShortSHA)
	Entities int64
	Edges    int64
	Err      string
	// errReason carries the raw failure from archRow to the handler (the
	// template sees the mapped Err; the log sees the raw text).
	errReason string
}

// archKindRow is one census line on the scope page.
type archKindRow struct {
	Kind  string
	Count int
}

// archEdgeRow is one matched-route edge.
type archEdgeRow struct {
	From string
	To   string
	Href string // the From endpoint's dossier (the route's declaring entity)
}

// archEntityRow is one entity-search hit (the dossier lives on the
// knowledge surface — the code graph has no facts, the dossier page
// handles both shapes).
type archEntityRow struct {
	Name  string
	Kind  string
	ID    string
	Href  string
	File  string
	Line  int
	Stamp string // ingested_repo (provenance at a glance)
}

// handleArchitecture renders GET /architecture — every code-graph scope
// under the knowledge root as identity-stamped revision rows. Wiki
// scopes are deliberately absent: they have their own surface.
func (s *Server) handleArchitecture(w http.ResponseWriter, r *http.Request) {
	scopes, mounted, err := s.knowledgeGate(r.Context())
	if err != nil {
		s.knowledgeRenderGateError(w, r, err)
		return
	}
	if !mounted {
		s.knowledgeRenderEmpty(w, r, "pages/architecture.html")
		return
	}
	var mine []string
	for _, sc := range scopes {
		if strings.HasPrefix(sc, codegraphScopePrefix) {
			mine = append(mine, sc)
		}
	}
	if len(mine) == 0 {
		// Distinct from "not mounted": the store is up, no graph has ever
		// been ingested — the next action is arming a code-graph workflow.
		s.render(w, r, "pages/architecture.html", map[string]any{"Mounted": true})
		return
	}
	sort.Strings(mine)
	rows := make([]archRepoRow, 0, len(mine))
	for _, name := range mine {
		ctx, cancel := context.WithTimeout(r.Context(), knowledgeStatsTimeout)
		row := archRow(ctx, s.knowledgeRoot, name)
		cancel()
		if row.Err != "" {
			// Per-row degrade, never a page failure (the KS-4 rule): one
			// wedged scope must not blind the fleet to its siblings.
			s.logger.Error("architecture scope stats", "scope", name, "err", row.errReason)
			rows = append(rows, archRepoRow{Name: name, Err: knowledgeErrText(errReason(row.errReason))})
			continue
		}
		rows = append(rows, row)
	}
	s.render(w, r, "pages/architecture.html", map[string]any{
		"Mounted": true,
		"Scopes":  rows,
	})
}

// archRow builds one landing row: a short-lived read-only open carrying
// the counts and the identity stamp. Never a held handle.
func archRow(ctx context.Context, root, name string) archRepoRow {
	st, err := store.OpenReadOnly(ctx, root, name)
	if err != nil {
		return archRepoRow{Name: name, Err: knowledgeErrText(err), errReason: err.Error()}
	}
	defer func() { _ = st.Close() }()
	stats, err := st.Stats(ctx)
	if err != nil {
		return archRepoRow{Name: name, Err: knowledgeErrText(err), errReason: err.Error()}
	}
	row := archRepoRow{
		Name:     name,
		Revision: archRevision(name),
		Entities: stats.Entities,
		Edges:    stats.Relations,
	}
	// The identity stamp: one probe-read (the importer stamps ALL
	// entities with the same value, so any one row answers for the
	// scope). Empty = a pre-stamping legacy scope; the UI displays that
	// honestly instead of guessing a repo from the folded slug.
	if ents, err := st.Entities(ctx, 1); err == nil && len(ents) > 0 {
		row.Repo = ents[0].Attributes["ingested_repo"]
	}
	return row
}

// errReason adapts a raw failure string to the error knowledgeErrText
// maps (the degrade path never re-wraps a real error — the text IS the
// evidence that survived).
func errReason(text string) error { return errText(text) }

type errText string

func (e errText) Error() string { return string(e) }

// archRevision splits the revision suffix off a codegraph scope name —
// the ShortSHA the importer folded in. Only the hex suffix after the
// LAST '-' counts; a slug carrying dashes stays intact on the left.
func archRevision(scope string) string {
	name := strings.TrimPrefix(scope, codegraphScopePrefix)
	if i := strings.LastIndex(name, "-"); i >= 0 {
		return name[i+1:]
	}
	return name
}

// architectureCheckScope is the scope page's 404 gate: the scope must
// EXIST (the store's listing — no grammar re-implemented) AND be a
// codegraph scope. The file header's "only codegraph scopes" invariant
// binds BOTH surfaces: the generic knowledgeCheckScope would serve a
// wiki scope here, where the "Revision" line splits the scope name at
// the last dash and presents the result as a git revision — a wiki
// scope would render confident nonsense.
func (s *Server) architectureCheckScope(w http.ResponseWriter, r *http.Request, scope string) bool {
	if !strings.HasPrefix(scope, codegraphScopePrefix) {
		if _, mounted, err := s.knowledgeGate(r.Context()); err == nil && mounted {
			scopes, _ := store.Scopes(r.Context(), s.knowledgeRoot)
			for _, sc := range scopes {
				if sc == scope {
					s.renderErrorStatus(w, r, http.StatusNotFound,
						"Scope "+scope+" is not a code graph — it lives on the Knowledge surface: /knowledge/"+url.PathEscape(scope))
					return false
				}
			}
		}
		s.renderErrorStatus(w, r, http.StatusNotFound, "Code graph not found: "+scope)
		return false
	}
	return s.knowledgeCheckScope(w, r, "pages/architecture_scope.html", scope)
}

// handleArchitectureScope renders GET /architecture/{scope} — one code
// graph: the kind census, the route map, and entity search. Entity
// dossiers stay on the knowledge surface (linked); these pages carry the
// GRAPH-level views the retired Architecture.md/model.c4 used to fake.
func (s *Server) handleArchitectureScope(w http.ResponseWriter, r *http.Request) {
	scope := r.PathValue("scope")
	if !s.architectureCheckScope(w, r, scope) {
		return
	}
	st, err := store.OpenReadOnly(r.Context(), s.knowledgeRoot, scope)
	if err != nil {
		s.logger.Error("architecture scope open", "scope", scope, "err", err)
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read the knowledge store: "+knowledgeErrText(err))
		return
	}
	defer func() { _ = st.Close() }()
	ctx := r.Context()

	data := map[string]any{
		"Scope":    scope,
		"Revision": archRevision(scope),
	}

	// Identity stamp (display, not verification — see the file comment).
	stamp := ""
	if ents, err := st.Entities(ctx, 1); err == nil && len(ents) > 0 {
		stamp = ents[0].Attributes["ingested_repo"]
	}
	data["Repo"] = stamp

	// Kind census — what the graph IS, in one table.
	entityKinds, err := st.EntityKindCounts(ctx)
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read the knowledge store: "+knowledgeErrText(err))
		return
	}
	kindRows := censusRows(entityKinds)
	relKinds, err := st.RelationKindCounts(ctx)
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read the knowledge store: "+knowledgeErrText(err))
		return
	}
	edgeRows := censusRows(relKinds)
	data["EntityKinds"] = kindRows
	data["EdgeKinds"] = edgeRows
	// Parked edges (#1135): edges whose target lives in another scope —
	// shown as one extra census row only when the scope holds any.
	pending, err := st.PendingRelationCount(ctx)
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read the knowledge store: "+knowledgeErrText(err))
		return
	}
	data["PendingEdges"] = pending

	// The route map: matched-route edges (cluster-mode linking). The
	// From endpoint links to its dossier; To IDs are shown raw (routes
	// are leaf endpoints — their dossier is one click away via search).
	routes, err := st.RelationsByKind(ctx, "matched-route", knowledgeListLimit+1)
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read the knowledge store: "+knowledgeErrText(err))
		return
	}
	truncated := len(routes) > knowledgeListLimit
	if truncated {
		routes = routes[:knowledgeListLimit]
	}
	edgeList := make([]archEdgeRow, 0, len(routes))
	for _, rel := range routes {
		edgeList = append(edgeList, archEdgeRow{
			From: rel.FromID,
			To:   rel.ToID,
			Href: knowledgeEntityPath(scope, rel.FromID),
		})
	}
	data["Routes"] = edgeList
	data["RoutesTruncated"] = truncated

	// Entity search — the scope page's ?q= contract, codegraph flavor.
	// The query is the shared search DSL (store.ParseSearchQuery): free
	// text plus kind:/path:/language:/generated: filters — the same
	// parser the graph_query search op calls. A malformed filter is
	// stated on the page, never silently treated as free text.
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	data["Query"] = q
	if q != "" {
		filter, perr := store.ParseSearchQuery(q)
		if perr != nil {
			data["SearchError"] = perr.Error()
		} else {
			hits, err := st.SearchEntitiesFiltered(ctx, filter, knowledgeListLimit)
			if err != nil {
				s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read the knowledge store: "+knowledgeErrText(err))
				return
			}
			rows := make([]archEntityRow, 0, len(hits))
			for _, e := range hits {
				line := 0
				if n, ok := archAtoi(e.Attributes["line"]); ok {
					line = n
				}
				rows = append(rows, archEntityRow{
					Name:  e.Name,
					Kind:  e.Kind,
					ID:    e.ID,
					Href:  knowledgeEntityPath(scope, e.ID),
					File:  e.Attributes["file"],
					Line:  line,
					Stamp: e.Attributes["ingested_repo"],
				})
			}
			data["Entities"] = rows
		}
	}
	s.render(w, r, "pages/architecture_scope.html", data)
}

// censusRows renders a counts map as sorted rows (kind order stable for
// tests and eyes; the store returns GROUP BY order, not sorted).
func censusRows(counts map[string]int) []archKindRow {
	kinds := make([]string, 0, len(counts))
	for k := range counts {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	rows := make([]archKindRow, 0, len(kinds))
	for _, k := range kinds {
		rows = append(rows, archKindRow{Kind: k, Count: counts[k]})
	}
	return rows
}

// archAtoi parses a non-negative integer attribute; garbage is absence.
func archAtoi(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int(r-'0')
	}
	return n, true
}
