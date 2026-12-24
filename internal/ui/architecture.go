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
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
	"github.com/Harmostes/harmostes/internal/ops"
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
	// ModTime is the scope file mtime (the durable import time the
	// staleness chip orders "latest ingested" by).
	ModTime   time.Time
	Staleness archStaleness
	Err       string
	// errReason carries the raw failure from archRow to the handler (the
	// template sees the mapped Err; the log sees the raw text).
	errReason string
}

// archStaleness is the freshness chip (#1138): what this page serves
// against the newest ingest for the same repo, plus the code-graph
// workflow's state. Served/Latest are the 12-hex revision suffixes;
// WorkflowState is the watcher's live text (pending trigger, last
// attempt failed, watching); WorkflowNote is the honest degrade when the
// workflow lookup itself was impossible (no client, API error).
type archStaleness struct {
	Served        string
	Latest        string
	LatestAge     string
	Stale         bool
	WorkflowState string
	WorkflowNote  string
}

// archLatest is one repo's newest ingested revision.
type archLatest struct {
	rev string
	mod time.Time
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
	// Staleness chip: served vs latest ingested per repo (grouped by the
	// unfolded stamp, legacy rows by their slug fold) + what the
	// code-graph workflow says. The store listing is already in hand; the
	// workflow states are one best-effort list call.
	states, wfNote := s.archWorkflowStates(r)
	latest := map[string]archLatest{}
	for _, row := range rows {
		if row.Err != "" {
			continue
		}
		key := archRepoKey(row.Repo, row.Name)
		cur, ok := latest[key]
		if !ok || row.ModTime.After(cur.mod) {
			latest[key] = archLatest{rev: row.Revision, mod: row.ModTime}
		}
	}
	for i := range rows {
		if rows[i].Err != "" {
			continue
		}
		key := archRepoKey(rows[i].Repo, rows[i].Name)
		rows[i].Staleness = archStalenessFor(key, rows[i].Revision, latest[key], states, wfNote)
	}
	s.render(w, r, "pages/architecture.html", map[string]any{
		"Mounted": true,
		"Scopes":  rows,
	})
}

// archRepoKey groups scopes by their repo identity: the unfolded
// ingested_repo stamp when present, else the scope name's slug fold.
func archRepoKey(repo, scope string) string {
	if repo != "" {
		return repo
	}
	name := strings.TrimPrefix(scope, codegraphScopePrefix)
	if i := strings.LastIndex(name, "-"); i >= 0 {
		return name[:i]
	}
	return name
}

// archStalenessFor builds the chip view for one served revision: served
// vs latest ingested (+ age) and the watcher state (or the degrade note,
// or the plain no-watcher statement).
func archStalenessFor(key, served string, latest archLatest, states map[string]string, wfNote string) archStaleness {
	st := archStaleness{Served: served, Latest: served, WorkflowState: states[key], WorkflowNote: wfNote}
	if latest.rev != "" {
		st.Latest = latest.rev
		if !latest.mod.IsZero() {
			st.LatestAge = archAge(time.Since(latest.mod))
		}
		st.Stale = latest.rev != served
	}
	if st.WorkflowState == "" && st.WorkflowNote == "" {
		st.WorkflowNote = "no workflow watches this repo"
	}
	return st
}

// archAge humanizes an import age the way the CLI/MCP summaries do.
func archAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return itoa(int(d.Minutes())) + "m"
	case d < 24*time.Hour:
		return itoa(int(d.Hours())) + "h"
	default:
		return itoa(int(d.Hours()/24)) + "d"
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// archAttemptInfo is the newest attempt of one workflow, as the chip
// needs it.
type archAttemptInfo struct {
	name  string
	phase string
	rev   string
	at    time.Time
}

// archWorkflowStates lists the code-graph-template workflows per repo
// (config.repo) and folds each repo's state into one line: pending
// trigger, last attempt failed/phase, disabled, or watching. Best
// effort: no client / API error returns a degrade note instead of
// pretending no workflow exists.
func (s *Server) archWorkflowStates(r *http.Request) (map[string]string, string) {
	if s.k8sClient == nil {
		return nil, "workflow state unavailable (no cluster client)"
	}
	wfs, err := s.listWorkflows(r, "")
	if err != nil {
		return nil, "workflow state unavailable: " + knowledgeErrText(err)
	}
	latest := map[string]archAttemptInfo{}
	attemptsNote := ""
	attempts, aerr := s.listAttempts(r, "")
	if aerr != nil {
		attemptsNote = "attempt state unavailable"
	} else {
		for i := range attempts {
			att := &attempts[i]
			wfName := att.Spec.WorkflowRef
			if slash := strings.LastIndex(wfName, "/"); slash >= 0 {
				wfName = wfName[slash+1:]
			}
			at := att.Status.LastRunAt.Time
			if at.IsZero() {
				at = att.CreationTimestamp.Time
			}
			info := archAttemptInfo{
				name:  att.Name,
				phase: att.Status.Phase,
				rev:   att.Spec.Objective.TargetedState,
				at:    at,
			}
			if cur, ok := latest[wfName]; ok {
				if info.at.Before(cur.at) || (info.at.Equal(cur.at) && info.name < cur.name) {
					continue
				}
			}
			latest[wfName] = info
		}
	}
	byRepo := map[string][]v1alpha1.Workflow{}
	for i := range wfs {
		wf := &wfs[i]
		if !strings.HasPrefix(wf.Spec.TemplateRef, graphTemplatePrefix) {
			continue
		}
		var cfg struct {
			Repo string `json:"repo"`
		}
		if len(wf.Spec.Config) > 0 {
			_ = json.Unmarshal(wf.Spec.Config, &cfg)
		}
		repo := strings.TrimSpace(cfg.Repo)
		if repo == "" {
			continue
		}
		byRepo[repo] = append(byRepo[repo], *wf)
	}
	states := map[string]string{}
	for repo, list := range byRepo {
		sort.SliceStable(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		parts := make([]string, 0, len(list))
		for _, wf := range list {
			parts = append(parts, archWorkflowStateText(wf, latest[wf.Name]))
		}
		state := strings.Join(parts, " · ")
		if attemptsNote != "" {
			state += "; " + attemptsNote
		}
		states[repo] = state
	}
	return states, ""
}

// graphTemplatePrefix mirrors ops.graph_status's archetype match: a
// watching workflow's templateRef names the code-graph template.
const graphTemplatePrefix = "code-graph"

// archWorkflowStateText renders one watching workflow's state line.
func archWorkflowStateText(wf v1alpha1.Workflow, last archAttemptInfo) string {
	if wf.Spec.Disabled {
		return "workflow " + wf.Name + " disabled"
	}
	if rev := wf.Annotations[v1alpha1.TriggerRevisionAnnotation]; rev != "" {
		return "pending trigger " + rev
	}
	if last.name != "" {
		if last.phase == "failed" {
			return "last attempt failed (" + last.name + " @ " + last.rev + ")"
		}
		return "last attempt " + last.phase + " (" + last.name + ")"
	}
	return "workflow " + wf.Name + " watching (no attempts yet)"
}

// archLatestIngested finds the newest ingested revision for the repo a
// scope belongs to (by the scope file mtime — the same durable time the
// landing uses).
func (s *Server) archLatestIngested(ctx context.Context, repo, scope string) archLatest {
	slug := ""
	if repo != "" {
		slug = codegraph.SlugFor(repo)
	} else {
		slug = archRepoKey("", scope)
	}
	prefix := codegraphScopePrefix + slug + "-"
	names, err := store.Scopes(ctx, s.knowledgeRoot)
	if err != nil {
		return archLatest{}
	}
	var best archLatest
	for _, name := range names {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		info, serr := os.Stat(filepath.Join(s.knowledgeRoot, name+".db"))
		if serr != nil {
			continue
		}
		mod := info.ModTime().UTC()
		if best.rev == "" || mod.After(best.mod) {
			best = archLatest{rev: archRevision(name), mod: mod}
		}
	}
	return best
}

// archRow builds one landing row: a short-lived read-only open carrying
// the counts and the identity stamp. Never a held handle.
func archRow(ctx context.Context, root, name string) archRepoRow {
	row := archRepoRow{Name: name}
	if info, serr := os.Stat(filepath.Join(root, name+".db")); serr == nil {
		row.ModTime = info.ModTime().UTC()
	}
	st, err := store.OpenReadOnly(ctx, root, name)
	if err != nil {
		row.Err = knowledgeErrText(err)
		row.errReason = err.Error()
		return row
	}
	defer func() { _ = st.Close() }()
	stats, err := st.Stats(ctx)
	if err != nil {
		row.Err = knowledgeErrText(err)
		row.errReason = err.Error()
		return row
	}
	row.Revision = archRevision(name)
	row.Entities = stats.Entities
	row.Edges = stats.Relations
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

	// Staleness chip (#1138): what this page serves vs the newest ingest
	// for the same repo, plus the code-graph workflow state.
	key := archRepoKey(stamp, scope)
	states, wfNote := s.archWorkflowStates(r)
	latest := s.archLatestIngested(ctx, stamp, scope)
	data["Staleness"] = archStalenessFor(key, archRevision(scope), latest, states, wfNote)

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

// archPathStep is one hop of the path view, with both endpoints'
// display fields resolved (the ops path answer carries ids + steps;
// the page shows names + file:line pointers and links the dossiers).
type archPathStep struct {
	FromKind string
	FromName string
	FromFile string
	FromLine int
	FromHref string
	Kind     string
	ToKind   string
	ToName   string
	ToFile   string
	ToLine   int
	ToHref   string
}

// handleArchitecturePath renders GET /architecture/{scope}/path?from=&to=
// (#1138): the shortest directed path between two entities over the
// code graph, straight from ops.GraphQuery's path op (one implementation
// — the UI does not walk relations itself). Missing params are a 400;
// an unknown entity is the 404 not-found path; a scope without an
// identity stamp says so instead of guessing a repo.
func (s *Server) handleArchitecturePath(w http.ResponseWriter, r *http.Request) {
	scope := r.PathValue("scope")
	if !s.architectureCheckScope(w, r, scope) {
		return
	}
	from := strings.TrimSpace(r.URL.Query().Get("from"))
	to := strings.TrimSpace(r.URL.Query().Get("to"))
	if from == "" || to == "" {
		s.renderErrorStatus(w, r, http.StatusBadRequest,
			"Path view needs both ends: /architecture/"+scope+"/path?from=<entity id or name>&to=<entity id or name>")
		return
	}
	st, err := store.OpenReadOnly(r.Context(), s.knowledgeRoot, scope)
	if err != nil {
		s.logger.Error("architecture path scope open", "scope", scope, "err", err)
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read the knowledge store: "+knowledgeErrText(err))
		return
	}
	stamp := ""
	if ents, eerr := st.Entities(r.Context(), 1); eerr == nil && len(ents) > 0 {
		stamp = ents[0].Attributes["ingested_repo"]
	}
	_ = st.Close()
	if stamp == "" {
		s.renderErrorStatus(w, r, http.StatusBadRequest,
			"Scope "+scope+" is unstamped (legacy) — the path view needs the ingested_repo identity stamp; re-import this revision to query it")
		return
	}
	view := map[string]any{
		"Scope":    scope,
		"Repo":     stamp,
		"Revision": archRevision(scope),
		"From":     from,
		"To":       to,
	}
	core := ops.NewWithClientAndKnowledge(nil, s.namespace, nil, s.knowledgeRoot)
	res, qerr := core.GraphQuery(r.Context(), ops.GraphQueryInput{
		Repo:   stamp,
		SHA:    archRevision(scope),
		Op:     ops.GraphOpPath,
		Target: from,
		To:     to,
	})
	if qerr != nil {
		if strings.Contains(qerr.Error(), "no entity") {
			s.renderErrorStatus(w, r, http.StatusNotFound, qerr.Error())
			return
		}
		s.renderErrorStatus(w, r, http.StatusBadRequest, qerr.Error())
		return
	}
	byID := map[string]ops.GraphEntity{}
	for _, e := range res.Entities {
		byID[e.ID] = e
	}
	steps := make([]archPathStep, 0, len(res.Steps))
	for _, stp := range res.Steps {
		f, t := byID[stp.From], byID[stp.To]
		steps = append(steps, archPathStep{
			FromKind: f.Kind, FromName: f.Name, FromFile: f.File, FromLine: f.Line,
			FromHref: knowledgeEntityPath(scope, f.ID),
			Kind:     stp.Kind,
			ToKind:   t.Kind, ToName: t.Name, ToFile: t.File, ToLine: t.Line,
			ToHref: knowledgeEntityPath(scope, t.ID),
		})
	}
	view["Steps"] = steps
	view["Note"] = res.Note
	s.render(w, r, "pages/architecture_path.html", view)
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
