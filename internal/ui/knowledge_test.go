package ui

// Handler tests for the Knowledge read views (KS-4): the four routes exist
// with and without a mounted store, unknown scopes/entities 404 through the
// error page path, the sealed store is only ever opened read-only (the
// handlers reach it through store.OpenReadOnly — a write through the same
// handle fails at the DB layer, proven at the store layer in 90d5883c),
// and slash-carrying entity IDs round-trip through the dossier URL.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// newKnowledgeServer builds a Server with the knowledge root wired (or
// deliberately not) and an httptest server fronting the real Routes() —
// auth middleware included, dev identity the way the fixture tests drive.
func newKnowledgeServer(t *testing.T, root string) *httptest.Server {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(nil, "test", logger, nil, nil)
	if err != nil {
		t.Fatalf("server: %v", err)
	}
	s.SetDevWriteEnabled(true)
	s.SetKnowledgeRoot(root)
	ts := httptest.NewServer(s.Routes())
	t.Cleanup(ts.Close)
	return ts
}

// knowledgeGet fetches a page as a dev identity and returns status + body.
func knowledgeGet(t *testing.T, ts *httptest.Server, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
	if err != nil {
		t.Fatalf("request %s: %v", path, err)
	}
	req.Header.Set("X-Harmostes-Dev-User", "ktest")
	req.Header.Set("Accept", "text/html")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("GET %s body: %v", path, err)
	}
	return resp.StatusCode, string(body)
}

// seedKnowledgeScope builds a real scope through the store's production
// Open path and closes it: three entities, two live facts, one wiki-vs-
// enriched adjudication (decision record), two relations, and an ambiguous
// tie (two same-class facts, no effectiveAt — the store test's pattern).
func seedKnowledgeScope(t *testing.T, root string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, root, "wiki-fixture")
	if err != nil {
		t.Fatalf("open scope: %v", err)
	}
	prov := func(ref string) model.Provenance {
		return model.Provenance{Attempt: "test/seed", Node: "seed", InputSHA: "sha-" + ref, At: time.Now().UTC()}
	}
	for _, e := range []model.EntityWrite{
		{ID: "wiki/Home", Kind: "page", Name: "Home", Description: "The wiki entry page", Provenance: prov("home")},
		{ID: "wiki/Cilium", Kind: "page", Name: "Cilium", Description: "Cilium NAT notes", Provenance: prov("cilium")},
		{ID: "concept/nat", Kind: "concept", Name: "NAT", Description: "", Provenance: prov("nat")},
	} {
		if err := st.UpsertEntity(ctx, e); err != nil {
			t.Fatalf("upsert entity %s: %v", e.ID, err)
		}
	}
	live := []model.FactWrite{
		{SubjectID: "wiki/Home", Predicate: "deployed-on", Object: "talos", Origin: model.OriginWiki, SourceRef: "wiki/Home.md", EffectiveAt: time.Now().UTC(), Provenance: prov("f1")},
		{SubjectID: "wiki/Home", Predicate: "review-gate", Object: "pr-review", Origin: model.OriginWiki, SourceRef: "wiki/Home.md", EffectiveAt: time.Now().UTC(), Provenance: prov("f2")},
	}
	for i, w := range live {
		if _, err := st.AddFact(ctx, w); err != nil {
			t.Fatalf("add live fact %d: %v", i, err)
		}
	}
	// wiki outranks enriched at equal recency: origin-rank adjudication,
	// the loser superseded, a decision record persisted.
	enriched := model.FactWrite{SubjectID: "wiki/Cilium", Predicate: "default-NAT-mode", Object: "gateway-SNAT", Origin: model.OriginEnriched, SourceRef: "agent-enrich", EffectiveAt: time.Now().UTC(), Provenance: prov("f3")}
	if _, err := st.AddFact(ctx, enriched); err != nil {
		t.Fatalf("add enriched fact: %v", err)
	}
	wiki := model.FactWrite{SubjectID: "wiki/Cilium", Predicate: "default-NAT-mode", Object: "full-SNAT", Origin: model.OriginWiki, SourceRef: "wiki/Cilium.md", EffectiveAt: time.Now().UTC(), Provenance: prov("f4")}
	res, err := st.AddFact(ctx, wiki)
	if err != nil {
		t.Fatalf("add wiki fact: %v", err)
	}
	if res.Resolution.Rule != "origin-rank" || !res.Resolution.IncomingIsWinner {
		t.Fatalf("seed must adjudicate by origin-rank: %+v", res.Resolution)
	}
	rec, err := st.DecisionRecord(ctx, "wiki/Cilium", "default-NAT-mode")
	if err != nil || rec == nil || rec.Rule != "origin-rank" {
		t.Fatalf("decision record: %+v err=%v", rec, err)
	}
	// The ambiguous tie: same origin class, no effectiveAt on either side
	// — the policy marks BOTH facts conflicting (ADR-0028 §5.3).
	tie1 := model.FactWrite{SubjectID: "wiki/Home", Predicate: "owner", Object: "team-a", Origin: model.OriginWiki, SourceRef: "wiki/Home.md", Provenance: prov("f5")}
	if _, err := st.AddFact(ctx, tie1); err != nil {
		t.Fatalf("add tie fact 1: %v", err)
	}
	tie2 := model.FactWrite{SubjectID: "wiki/Home", Predicate: "owner", Object: "team-b", Origin: model.OriginWiki, SourceRef: "wiki/Home.md", Provenance: prov("f6")}
	if _, err := st.AddFact(ctx, tie2); err != nil {
		t.Fatalf("add tie fact 2: %v", err)
	}
	conflicts, err := st.ConflictingFacts(ctx, 10)
	if err != nil || len(conflicts) != 2 {
		t.Fatalf("seed conflicts: n=%d err=%v", len(conflicts), err)
	}
	for _, rel := range []model.Relation{
		{FromID: "wiki/Home", ToID: "wiki/Cilium", Kind: "links", Description: "related notes", Provenance: prov("r1")},
		{FromID: "concept/nat", ToID: "wiki/Home", Kind: "explains", Description: "concept explained on Home", Provenance: prov("r2")},
		{FromID: "wiki/Cilium", ToID: "concept/nat", Kind: "describes", Description: "page about the concept", Provenance: prov("r3")},
	} {
		if err := st.UpsertRelation(ctx, rel); err != nil {
			t.Fatalf("upsert relation %s->%s: %v", rel.FromID, rel.ToID, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close seeded scope: %v", err)
	}
}

func TestKnowledgeUnmountedRendersInertEmptyState(t *testing.T) {
	ts := newKnowledgeServer(t, "")
	for _, path := range []string{"/knowledge", "/knowledge/any-scope", "/knowledge/any-scope/entities/wiki/Home", "/knowledge/any-scope/conflicts"} {
		status, body := knowledgeGet(t, ts, path)
		if status != http.StatusOK {
			t.Fatalf("GET %s: status %d, want 200 (routes are stable without a store)", path, status)
		}
		if !strings.Contains(body, "Knowledge store not mounted on the UI — set worker.knowledge in the deployment values.") {
			t.Errorf("GET %s: inert empty state sentence missing", path)
		}
	}
}

func TestKnowledgeMissingDirRendersInertEmptyState(t *testing.T) {
	// The claim is configured but the directory is not provisioned yet
	// (volume startup race): same inert posture as unmounted — never an
	// error page, never a half-empty table.
	ts := newKnowledgeServer(t, t.TempDir()+"/absent")
	status, body := knowledgeGet(t, ts, "/knowledge")
	if status != http.StatusOK || !strings.Contains(body, "Knowledge store not mounted") {
		t.Fatalf("GET /knowledge with missing dir: status %d — want the inert empty state", status)
	}
}

func TestKnowledgeScopesTableRendersCounts(t *testing.T) {
	root := t.TempDir()
	seedKnowledgeScope(t, root)
	ts := newKnowledgeServer(t, root)

	status, body := knowledgeGet(t, ts, "/knowledge")
	if status != http.StatusOK {
		t.Fatalf("GET /knowledge: status %d", status)
	}
	for _, hook := range []string{"knowledge-scope-table", "knowledge-scope-row-wiki-fixture", "knowledge-scope-name"} {
		if !strings.Contains(body, `data-testid="`+hook+`"`) {
			t.Errorf("scopes page missing data-testid=%s", hook)
		}
	}
	if !strings.Contains(body, "wiki-fixture") {
		t.Error("scopes page does not render the seeded scope")
	}
	// The scope cell links the dossier list.
	if !strings.Contains(body, `href="/knowledge/wiki-fixture"`) {
		t.Error("scope cell does not link the scope page")
	}
}

// One wedged scope must not blind the fleet to its siblings. The dominant
// wedge is a hot journal a killed Attempt Job leaves behind (pod eviction,
// OOM, node drain): a mode=ro connection cannot roll it back
// (SQLITE_READONLY_ROLLBACK), so every read on THAT scope fails until the
// next writer Open — but the table must still render, with the wedged row
// degraded to an unreadable chip naming the heal. The test seeds the same
// per-scope-failure class three ways (garbage db file, a name the scope
// grammar rejects) beside a healthy scope and asserts the page stays 200
// with all rows present. (Fleet review #1091: the all-or-nothing loop
// 500'd the whole table on the first stats error.)
func TestKnowledgeScopesTableDegradesPerRow(t *testing.T) {
	root := t.TempDir()
	seedKnowledgeScope(t, root)
	// A scope file that is not a sqlite database: OpenReadOnly's PRAGMA
	// loop fails on it — the same handler path a hot journal takes.
	if err := os.WriteFile(filepath.Join(root, "wedged.db"), []byte("not a database"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A stray file Scopes() lists but the scope grammar rejects.
	if err := os.WriteFile(filepath.Join(root, "Foo.db"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := newKnowledgeServer(t, root)

	status, body := knowledgeGet(t, ts, "/knowledge")
	if status != http.StatusOK {
		t.Fatalf("GET /knowledge with one wedged scope: status %d — one unreadable scope must not fail the table", status)
	}
	// The healthy sibling still renders its numbers.
	if !strings.Contains(body, `data-testid="knowledge-scope-row-wiki-fixture"`) {
		t.Error("healthy scope row missing from the degraded table")
	}
	// Both wedged rows degrade to the unreadable chip — none fails the page.
	for _, name := range []string{"wedged", "Foo"} {
		if !strings.Contains(body, `data-testid="knowledge-scope-row-`+name+`"`) {
			t.Errorf("wedged scope %s vanished from the table — it must degrade to a row", name)
		}
	}
	if !strings.Contains(body, `data-testid="knowledge-scope-unavailable"`) || !strings.Contains(body, "unreadable") {
		t.Error("degraded row does not carry the unreadable chip")
	}
	// The per-scope page still fails honestly for the wedged scope, with
	// operator language instead of a raw sqlite errno.
	status, body = knowledgeGet(t, ts, "/knowledge/wedged")
	if status != http.StatusInternalServerError {
		t.Fatalf("GET /knowledge/wedged: status %d, want 500", status)
	}
	if strings.Contains(body, "SQLITE") || strings.Contains(body, "readonly database") {
		t.Error("per-scope error page leaks the raw sqlite errno — map it through knowledgeErrText")
	}
}

func TestKnowledgeUnknownScopeIs404(t *testing.T) {
	root := t.TempDir()
	seedKnowledgeScope(t, root)
	ts := newKnowledgeServer(t, root)

	for _, path := range []string{"/knowledge/ghost-scope", "/knowledge/ghost-scope/entities/wiki/Home", "/knowledge/ghost-scope/conflicts"} {
		status, body := knowledgeGet(t, ts, path)
		if status != http.StatusNotFound {
			t.Fatalf("GET %s: status %d, want 404", path, status)
		}
		if !strings.Contains(body, "Knowledge scope not found") {
			t.Errorf("GET %s: error page text missing", path)
		}
	}
}

func TestKnowledgeScopeListsEntitiesAndSearches(t *testing.T) {
	root := t.TempDir()
	seedKnowledgeScope(t, root)
	ts := newKnowledgeServer(t, root)

	status, body := knowledgeGet(t, ts, "/knowledge/wiki-fixture")
	if status != http.StatusOK {
		t.Fatalf("GET scope: status %d", status)
	}
	if !strings.Contains(body, `data-testid="knowledge-entity-table"`) {
		t.Error("scope page missing the entity table hook")
	}
	if got := strings.Count(body, `data-testid="knowledge-entity-id"`); got != 3 {
		t.Errorf("entity rows = %d, want 3 (the seed's entities)", got)
	}
	// The dossier href escapes the slash inside the entity ID.
	if !strings.Contains(body, `href="/knowledge/wiki-fixture/entities/wiki%2FCilium"`) {
		t.Error("entity link does not escape the slash-carrying ID")
	}

	// ?q= switches to the store's search: Cilium survives, Home does not.
	status, body = knowledgeGet(t, ts, "/knowledge/wiki-fixture?q=Cilium")
	if status != http.StatusOK {
		t.Fatalf("GET scope?q=: status %d", status)
	}
	if got := strings.Count(body, `data-testid="knowledge-entity-id"`); got != 1 {
		t.Errorf("search rows = %d, want 1 (Cilium only)", got)
	}
	if !strings.Contains(body, "wiki/Cilium") {
		t.Error("search result missing wiki/Cilium")
	}
}

func TestKnowledgeDossierRendersFactsRecordsRelations(t *testing.T) {
	root := t.TempDir()
	seedKnowledgeScope(t, root)
	ts := newKnowledgeServer(t, root)

	// The rendered href verbatim: escaped ID in, dossier out (the mux
	// decodes the segment; the handler sees wiki/Cilium again).
	status, body := knowledgeGet(t, ts, "/knowledge/wiki-fixture/entities/wiki%2FCilium")
	if status != http.StatusOK {
		t.Fatalf("GET dossier: status %d", status)
	}
	if !strings.Contains(body, `data-testid="knowledge-dossier"`) {
		t.Error("dossier missing its hook")
	}
	if !strings.Contains(body, `data-testid="knowledge-fact-table"`) {
		t.Error("dossier missing the fact table")
	}
	if !strings.Contains(body, `data-testid="knowledge-record-banner"`) {
		t.Error("dossier missing the decision-record banner")
	}
	if !strings.Contains(body, "origin-rank") {
		t.Error("decision-record banner does not name the rule")
	}
	if !strings.Contains(body, `data-testid="knowledge-relation-out-table"`) || !strings.Contains(body, `data-testid="knowledge-relation-in-table"`) {
		t.Error("dossier missing the relation tables")
	}
	// FactsFor returns every lifecycle status: the adjudicated pair shows
	// current + superseded with the chip classes.
	if !strings.Contains(body, "chip--ok") || !strings.Contains(body, "chip--warn") {
		t.Error("fact statuses do not carry the chip vocabulary")
	}
	// A raw pasted multi-segment URL lands on the same dossier ({id...}).
	status, body = knowledgeGet(t, ts, "/knowledge/wiki-fixture/entities/wiki/Cilium")
	if status != http.StatusOK || !strings.Contains(body, `data-testid="knowledge-dossier"`) {
		t.Fatalf("GET raw pasted dossier URL: status %d — the rest-wildcard must decode it to the same entity", status)
	}
}

func TestKnowledgeUnknownEntityIs404(t *testing.T) {
	root := t.TempDir()
	seedKnowledgeScope(t, root)
	ts := newKnowledgeServer(t, root)

	status, body := knowledgeGet(t, ts, "/knowledge/wiki-fixture/entities/wiki%2FGhost")
	if status != http.StatusNotFound {
		t.Fatalf("GET ghost entity: status %d, want 404", status)
	}
	if !strings.Contains(body, "Knowledge entity not found") {
		t.Error("error page text missing")
	}
}

func TestKnowledgeConflictsRendersQueue(t *testing.T) {
	root := t.TempDir()
	seedKnowledgeScope(t, root)
	ts := newKnowledgeServer(t, root)

	status, body := knowledgeGet(t, ts, "/knowledge/wiki-fixture/conflicts")
	if status != http.StatusOK {
		t.Fatalf("GET conflicts: status %d", status)
	}
	if !strings.Contains(body, `data-testid="knowledge-conflict-table"`) {
		t.Error("conflicts page missing the table hook")
	}
	// Exactly the seeded tie: two same-class facts, no effectiveAt.
	if got := strings.Count(body, "<tr>"); got != 3 {
		t.Errorf("conflict table rows = %d (incl. header), want 3", got)
	}
	if !strings.Contains(body, "team-a") || !strings.Contains(body, "team-b") {
		t.Error("conflict rows missing the tied objects")
	}
	if !strings.Contains(body, "conflict-resolution workflow (KS-8)") {
		t.Error("the read-only KS-8 note is missing")
	}
}

func TestKnowledgeErrTextMapsRollbackToHeal(t *testing.T) {
	if got := knowledgeErrText(errors.New("attempt to write a readonly database (SQLITE_READONLY_ROLLBACK, 776)")); !strings.Contains(got, "a writer pass will recover the journal") {
		t.Errorf("ro-rollback error must map to the recovery hint, got %q", got)
	}
	if got := knowledgeErrText(errors.New("file is not a database")); got != "unreadable" {
		t.Errorf("non-rollback errors must stay generic, got %q", got)
	}
}
