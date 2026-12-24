package ui

// The Knowledge read views (KS-4, ADR-0028 §6): four read-only pages over
// the sealed knowledge store. Every open is store.OpenReadOnly — the UI
// reads the store the worker writes and can never unseal it (sqlite itself
// rejects writes on a mode=ro connection). Scope names and limits are
// validated exactly once, at the store's entry: handlers pass URL values
// straight through and only interpret the store's answers.

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// knowledgeListLimit caps the UI's store listings: the pages stay inside
// the store's own 1..500 cap discipline (checkListLimit rejects the rest).
const knowledgeListLimit = 200

// knowledgeStatsTimeout bounds one scope's open+Stats round-trip on the
// scopes page: N scopes × 8 COUNT queries must not let one wedged sqlite
// file hang the whole page past the request's own patience.
const knowledgeStatsTimeout = 5 * time.Second

// factStatusClass maps a fact lifecycle status onto the console's chip
// vocabulary (the attempts page's state chips): current renders ok,
// conflicting renders fail, superseded/retracted render warn.
func factStatusClass(status string) string {
	switch status {
	case "current":
		return "chip chip--ok"
	case "conflicting":
		return "chip chip--fail"
	case "superseded", "retracted":
		return "chip chip--warn"
	default:
		return "chip"
	}
}

// knowledgeEntityPath builds the dossier URL for an entity. Entity IDs
// carry slashes (wiki/Home, repo/x@sha/f.go#Sym) — PathEscape keeps them
// inside one URL segment; the {id...} route decodes the segment back, so
// raw pasted multi-segment URLs land on the same dossier too.
func knowledgeEntityPath(scope, id string) string {
	return "/knowledge/" + scope + "/entities/" + url.PathEscape(id)
}

// knowledgeScopeRow is one scopes-table row: the scope name plus the Stats
// snapshot taken through a short-lived read-only open. Err != nil means the
// row degraded (hot journal from a killed writer, not-a-db file, a name
// that fails the scope grammar) — the row renders with an unreadable chip
// and em-dash counts; the TABLE never fails on one wedged scope (a
// mode=ro connection cannot roll a hot journal back — SQLITE_READONLY_
// ROLLBACK — so any writer Job's next Open heals it; the UI just reports).
type knowledgeScopeRow struct {
	Name        string
	Entities    int64
	Facts       int64
	Conflicting int64
	Err         string
}

// knowledgeEntityRow is one entity-list row. Href is precomputed because
// entity IDs carry slashes — the template must not re-learn URL rules.
type knowledgeEntityRow struct {
	ID      string
	Kind    string
	Updated string
	Href    string
}

// knowledgeFactRow is one dossier facts-table row.
type knowledgeFactRow struct {
	Predicate   string
	Object      string
	Status      string
	StatusClass string
	Effective   string
	Source      string
}

// knowledgeRelationRow is one dossier relations row; Other is the far end.
type knowledgeRelationRow struct {
	Kind        string
	Other       string
	Description string
}

// knowledgeRecordRow is one decision-record banner: the durable machine
// record of one adjudication (ADR-0028 §5.2).
type knowledgeRecordRow struct {
	Predicate string
	Rule      string
	Reason    string
	Accepted  string
	CreatedAt string
}

// knowledgeGate resolves the store listing every per-scope handler starts
// from: the scope names, whether the store is mounted at all, and any hard
// error. "Not mounted" folds three honest states into one inert posture —
// unset root, and a directory that does not exist yet (volume provision
// race) — while real IO/DB errors surface as errors, not as emptiness.
func (s *Server) knowledgeGate(ctx context.Context) ([]string, bool, error) {
	if s.knowledgeRoot == "" {
		return nil, false, nil
	}
	scopes, err := store.Scopes(ctx, s.knowledgeRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return scopes, true, nil
}

// knowledgeRenderEmpty renders a page's inert empty state (unmounted
// store): routes exist, the page renders, nothing pretends to read.
func (s *Server) knowledgeRenderEmpty(w http.ResponseWriter, r *http.Request, page string) {
	s.render(w, r, page, map[string]any{"Mounted": false})
}

// knowledgeRenderGateError renders the shared failure path for store
// listing errors (status-coded — the write-path lesson applies to reads).
func (s *Server) knowledgeRenderGateError(w http.ResponseWriter, r *http.Request, err error) {
	s.logger.Error("knowledge store", "err", err)
	s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read the knowledge store: "+knowledgeErrText(err))
}

// knowledgeCheckScope is the 404 gate for the per-scope pages: the scope
// must be a real store under the root. The store package owns scope
// validation (name rx, file layout); the UI only asks its public Scopes
// listing, so no store internal is re-implemented here.
func (s *Server) knowledgeCheckScope(w http.ResponseWriter, r *http.Request, page, scope string) bool {
	scopes, mounted, err := s.knowledgeGate(r.Context())
	if err != nil {
		s.knowledgeRenderGateError(w, r, err)
		return false
	}
	if !mounted {
		s.knowledgeRenderEmpty(w, r, page)
		return false
	}
	for _, sc := range scopes {
		if sc == scope {
			return true
		}
	}
	s.renderErrorStatus(w, r, http.StatusNotFound, "Knowledge scope not found: "+scope)
	return false
}

// handleKnowledgeScopes renders GET /knowledge — every scope under the
// knowledge root with its row counts. Scopes sort by name (the store's
// Scopes listing is os.ReadDir order); each scope's numbers come from a
// short-lived OpenReadOnly + Stats, never a held handle.
func (s *Server) handleKnowledgeScopes(w http.ResponseWriter, r *http.Request) {
	scopes, mounted, err := s.knowledgeGate(r.Context())
	if err != nil {
		s.knowledgeRenderGateError(w, r, err)
		return
	}
	if !mounted {
		s.knowledgeRenderEmpty(w, r, "pages/knowledge.html")
		return
	}
	rows := make([]knowledgeScopeRow, 0, len(scopes))
	for _, name := range scopes {
		ctx, cancel := context.WithTimeout(r.Context(), knowledgeStatsTimeout)
		stats, err := knowledgeScopeStats(ctx, s.knowledgeRoot, name)
		cancel()
		if err != nil {
			// Per-row degrade, never a page failure: one wedged scope
			// (killed writer's hot journal — exactly what an evicted
			// Attempt Job leaves) must not blind the fleet to every
			// healthy sibling. The next writer Open recovers the file.
			s.logger.Error("knowledge scope stats", "scope", name, "err", err)
			rows = append(rows, knowledgeScopeRow{Name: name, Err: knowledgeErrText(err)})
			continue
		}
		rows = append(rows, knowledgeScopeRow{
			Name:        name,
			Entities:    stats.Entities,
			Facts:       stats.FactsCurrent,
			Conflicting: stats.FactsConflicting,
		})
	}
	s.render(w, r, "pages/knowledge.html", map[string]any{
		"Mounted": true,
		"Scopes":  rows,
	})
}

// knowledgeErrText maps a store read failure onto operator language. The
// dominant ro-read failure is SQLITE_READONLY_ROLLBACK: a killed writer's
// hot journal cannot be rolled back by a mode=ro connection, so every read
// fails until the next writer Open — the raw sqlite errno gives the
// operator no hint of that, so the chip names the heal instead.
func knowledgeErrText(err error) string {
	if strings.Contains(err.Error(), "readonly database") {
		return "unreadable — a writer pass will recover the journal"
	}
	return "unreadable"
}

// knowledgeScopeStats opens one scope read-only and takes its Stats
// snapshot. The handle is closed before return — the scopes page holds no
// sqlite handles between scopes.
func knowledgeScopeStats(ctx context.Context, root, name string) (store.Stats, error) {
	st, err := store.OpenReadOnly(ctx, root, name)
	if err != nil {
		return store.Stats{}, err
	}
	defer func() { _ = st.Close() }()
	return st.Stats(ctx)
}

// handleKnowledgeScope renders GET /knowledge/{scope} — the scope's entity
// list, newest-updated first from the store. ?q= switches to the store's
// SearchEntities (FTS + substring sweep); the empty query is the browse-all
// path, not a store call with a stub query.
func (s *Server) handleKnowledgeScope(w http.ResponseWriter, r *http.Request) {
	scope := r.PathValue("scope")
	if !s.knowledgeCheckScope(w, r, "pages/knowledge_scope.html", scope) {
		return
	}
	st, err := store.OpenReadOnly(r.Context(), s.knowledgeRoot, scope)
	if err != nil {
		s.logger.Error("knowledge scope open", "scope", scope, "err", err)
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to open knowledge scope "+scope+": "+err.Error())
		return
	}
	defer func() { _ = st.Close() }()

	q := strings.TrimSpace(r.URL.Query().Get("q"))
	var entities []model.Entity
	if q != "" {
		entities, err = st.SearchEntities(r.Context(), q, knowledgeListLimit)
	} else {
		entities, err = st.Entities(r.Context(), knowledgeListLimit)
	}
	if err != nil {
		s.logger.Error("knowledge entities", "scope", scope, "err", err)
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to list entities: "+knowledgeErrText(err))
		return
	}
	rows := make([]knowledgeEntityRow, 0, len(entities))
	for _, e := range entities {
		rows = append(rows, knowledgeEntityRow{
			ID:      e.ID,
			Kind:    e.Kind,
			Updated: e.UpdatedAt.Format("2006-01-02 15:04"),
			Href:    knowledgeEntityPath(scope, e.ID),
		})
	}
	s.render(w, r, "pages/knowledge_scope.html", map[string]any{
		"Mounted":  true,
		"Scope":    scope,
		"Query":    q,
		"Count":    len(rows),
		"Entities": rows,
	})
}

// handleKnowledgeEntity renders GET /knowledge/{scope}/entities/{id} — the
// dossier: the entity, its facts (every lifecycle status — losing rows
// stay, ADR-0028 §5.2), the decision records its predicates carry, and the
// relations in both directions. A missing entity 404s through the error
// page path.
func (s *Server) handleKnowledgeEntity(w http.ResponseWriter, r *http.Request) {
	scope := r.PathValue("scope")
	id := r.PathValue("id")
	if !s.knowledgeCheckScope(w, r, "pages/knowledge_entity.html", scope) {
		return
	}
	st, err := store.OpenReadOnly(r.Context(), s.knowledgeRoot, scope)
	if err != nil {
		s.logger.Error("knowledge scope open", "scope", scope, "err", err)
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to open knowledge scope "+scope+": "+err.Error())
		return
	}
	defer func() { _ = st.Close() }()
	ctx := r.Context()

	entity, err := st.Entity(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.renderErrorStatus(w, r, http.StatusNotFound, "Knowledge entity not found: "+id)
			return
		}
		s.logger.Error("knowledge entity", "scope", scope, "id", id, "err", err)
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read entity: "+knowledgeErrText(err))
		return
	}

	facts, err := st.FactsFor(ctx, id)
	if err != nil {
		s.logger.Error("knowledge facts", "scope", scope, "id", id, "err", err)
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read facts: "+knowledgeErrText(err))
		return
	}
	factRows := make([]knowledgeFactRow, 0, len(facts))
	predicates := map[string]bool{}
	for _, f := range facts {
		predicates[f.Predicate] = true
		factRows = append(factRows, knowledgeFactRow{
			Predicate:   f.Predicate,
			Object:      f.Object,
			Status:      string(f.Status),
			StatusClass: factStatusClass(string(f.Status)),
			Effective:   knowledgeTime(f.EffectiveAt),
			Source:      f.SourceRef,
		})
	}

	// One decision record per adjudicated predicate (DecisionRecord is
	// keyed subject+predicate; a subject rarely carries more than one).
	// Sorted for a deterministic render.
	var recordRows []knowledgeRecordRow
	for _, pred := range sortedPredicates(predicates) {
		rec, err := st.DecisionRecord(ctx, id, pred)
		if err != nil {
			s.logger.Error("knowledge decision record", "scope", scope, "id", id, "predicate", pred, "err", err)
			s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read decision record: "+knowledgeErrText(err))
			return
		}
		if rec == nil {
			continue
		}
		accepted := "—"
		if rec.AcceptedFactID > 0 {
			accepted = "#" + strconv.FormatInt(rec.AcceptedFactID, 10)
		}
		recordRows = append(recordRows, knowledgeRecordRow{
			Predicate: rec.Predicate,
			Rule:      rec.Rule,
			Reason:    rec.Reason,
			Accepted:  accepted,
			CreatedAt: rec.CreatedAt.Format("2006-01-02 15:04"),
		})
	}

	relationsOut, err := st.RelationsFrom(ctx, id)
	if err != nil {
		s.logger.Error("knowledge relations from", "scope", scope, "id", id, "err", err)
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read relations: "+knowledgeErrText(err))
		return
	}
	relationsIn, err := st.RelationsTo(ctx, id)
	if err != nil {
		s.logger.Error("knowledge relations to", "scope", scope, "id", id, "err", err)
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read relations: "+knowledgeErrText(err))
		return
	}

	data := map[string]any{
		"Mounted":   true,
		"Scope":     scope,
		"ScopeHref": "/knowledge/" + scope,
		"Entity":    entity,
		"Updated":   entity.UpdatedAt.Format("2006-01-02 15:04"),
		"Created":   entity.CreatedAt.Format("2006-01-02 15:04"),
		"Records":   recordRows,
		"Facts":     factRows,
		"Out":       knowledgeRelationRows(relationsOut, id),
		"In":        knowledgeRelationRows(relationsIn, id),
	}
	// Code-graph scopes carry the path view (item #1138): the dossier
	// links into /architecture/{scope}/path with this entity as the from
	// end. Wiki scopes have no graph — no form.
	if strings.HasPrefix(scope, codegraphScopePrefix) {
		data["PathAction"] = "/architecture/" + scope + "/path"
		data["PathFrom"] = id
	}
	s.render(w, r, "pages/knowledge_entity.html", data)
}

// handleKnowledgeConflicts renders GET /knowledge/{scope}/conflicts — the
// store's unresolved ties, newest first (the store orders by id). Read-only
// by design: resolution ships with the conflict-resolution workflow (KS-8).
func (s *Server) handleKnowledgeConflicts(w http.ResponseWriter, r *http.Request) {
	scope := r.PathValue("scope")
	if !s.knowledgeCheckScope(w, r, "pages/knowledge_conflicts.html", scope) {
		return
	}
	st, err := store.OpenReadOnly(r.Context(), s.knowledgeRoot, scope)
	if err != nil {
		s.logger.Error("knowledge scope open", "scope", scope, "err", err)
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to open knowledge scope "+scope+": "+err.Error())
		return
	}
	defer func() { _ = st.Close() }()

	conflicts, err := st.ConflictingFacts(r.Context(), knowledgeListLimit)
	if err != nil {
		s.logger.Error("knowledge conflicting facts", "scope", scope, "err", err)
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to read conflicts: "+knowledgeErrText(err))
		return
	}
	type conflictRow struct {
		Subject     string
		SubjectHref string
		Predicate   string
		Object      string
		FirstSeen   string
		Source      string
	}
	rows := make([]conflictRow, 0, len(conflicts))
	for _, f := range conflicts {
		rows = append(rows, conflictRow{
			Subject:     f.SubjectID,
			SubjectHref: knowledgeEntityPath(scope, f.SubjectID),
			Predicate:   f.Predicate,
			Object:      f.Object,
			FirstSeen:   f.CreatedAt.Format("2006-01-02 15:04"),
			Source:      f.SourceRef,
		})
	}
	s.render(w, r, "pages/knowledge_conflicts.html", map[string]any{
		"Mounted":   true,
		"Scope":     scope,
		"ScopeHref": "/knowledge/" + scope,
		"Count":     len(rows),
		"Conflicts": rows,
	})
}

// knowledgeRelationRows renders relation edges for the dossier tables; the
// Other end is the side that is not the dossier's subject.
func knowledgeRelationRows(relations []model.Relation, self string) []knowledgeRelationRow {
	rows := make([]knowledgeRelationRow, 0, len(relations))
	for _, rel := range relations {
		other := rel.ToID
		if other == self {
			other = rel.FromID
		}
		rows = append(rows, knowledgeRelationRow{
			Kind:        rel.Kind,
			Other:       other,
			Description: rel.Description,
		})
	}
	return rows
}

// knowledgeTime renders a fact time for the dossier table; an unknown
// effective time (zero — the ambiguous-tie shape) says so instead of
// rendering a fake epoch.
func knowledgeTime(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.Format("2006-01-02 15:04")
}

// sortedPredicates returns the predicate set in sorted order — the
// decision-record sweep is deterministic.
func sortedPredicates(predicates map[string]bool) []string {
	out := make([]string, 0, len(predicates))
	for p := range predicates {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}
