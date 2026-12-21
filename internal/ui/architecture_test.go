package ui

// architecture_test.go — the code-graph views (item 9, epic #1076), in
// the KS-4 test shape: real server over Routes(), production-path seeds
// (store.Open + UpsertEntity/UpsertRelation), status + data-testid
// substring assertions.

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// archAt is the deterministic clock for seeds (no wall time in asserts).
var archAt = time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)

// archProv is the minimum provenance every write needs.
func archProv(input string) model.Provenance {
	return model.Provenance{Attempt: "att-arch", Node: "seed", InputSHA: input, At: archAt}
}

// archSeedScope hand-builds one codegraph scope the way the importer
// leaves it: entities stamped with ingested_repo, a matched-route edge
// linking a consumer module to a served route.
func archSeedScope(t *testing.T, root, scope, repo string, entities int) {
	t.Helper()
	st, err := store.Open(context.Background(), root, scope)
	if err != nil {
		t.Fatalf("open %s: %v", scope, err)
	}
	for i := 0; i < entities; i++ {
		kind, name := "module", "src"
		if i == 1 {
			kind, name = "route", "/api/orders/list"
		}
		if err := st.UpsertEntity(context.Background(), model.EntityWrite{
			ID: kind + "-" + name, Kind: kind, Name: name,
			Attributes: map[string]string{
				"file": "src/routes/orders.js", "line": "8",
				"repo": repo, "ingested_repo": repo,
			},
			Provenance: archProv("sha-" + scope),
		}); err != nil {
			t.Fatalf("upsert entity: %v", err)
		}
	}
	// The matched-route edge only when BOTH endpoints were seeded (the
	// store enforces FKs — an edge into nothing refuses, by design).
	if entities >= 2 {
		if err := st.UpsertRelation(context.Background(), model.RelationWrite{
			FromID: "module-src", ToID: "route-/api/orders/list", Kind: "matched-route",
			Provenance: archProv("sha-" + scope),
		}); err != nil {
			t.Fatalf("upsert relation: %v", err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

// archServer mounts the UI with a knowledge root ("" = unmounted).
func archServer(t *testing.T, root string) *httptest.Server {
	t.Helper()
	logw := io.Discard
	if os.Getenv("ARCH_TEST_DEBUG") != "" {
		logw = os.Stderr
	}
	logger := slog.New(slog.NewTextHandler(logw, nil))
	s, err := New(nil, "test", logger, nil, nil)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	s.SetDevWriteEnabled(true)
	s.SetKnowledgeRoot(root)
	ts := httptest.NewServer(s.Routes())
	t.Cleanup(ts.Close)
	return ts
}

func archGet(t *testing.T, ts *httptest.Server, path string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("X-Harmostes-Dev-User", "tester")
	rec := httptest.NewRecorder()
	ts.Config.Handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestArchitectureUnmountedIsEmpty(t *testing.T) {
	ts := archServer(t, "") // empty root = unmounted
	code, body := archGet(t, ts, "/architecture")
	if code != 200 {
		t.Fatalf("GET /architecture = %d, want 200 (routes exist even unmounted — surface stability)", code)
	}
	if !strings.Contains(body, "Knowledge store not mounted") {
		t.Error("unmounted store must render the inert empty state")
	}
}

func TestArchitectureNoScopesIsEmpty(t *testing.T) {
	// The store exists and holds a WIKI scope — the architecture surface
	// must still show its own empty state, not the wiki scope.
	root := t.TempDir()
	st, err := store.Open(context.Background(), root, "wiki-harmostes")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEntity(context.Background(), model.EntityWrite{
		ID: "e", Kind: "page", Name: "Home", Provenance: archProv("s"),
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	ts := archServer(t, root)
	code, body := archGet(t, ts, "/architecture")
	if code != 200 || !strings.Contains(body, "No Code Graphs Ingested Yet") {
		t.Fatalf("wiki-only store must render the no-graphs empty state (code=%d)", code)
	}
}

func TestArchitectureLandingRowsStamped(t *testing.T) {
	root := t.TempDir()
	archSeedScope(t, root, "codegraph-acme-widget-abc1234def0", "acme/widget", 2)
	archSeedScope(t, root, "codegraph-acme-widget-999999999999", "acme/widget", 1)
	ts := archServer(t, root)

	code, body := archGet(t, ts, "/architecture")
	if code != 200 {
		t.Fatalf("GET /architecture = %d", code)
	}
	for _, want := range []string{
		`data-testid="arch-repo-table"`,
		`data-testid="arch-repo-row-codegraph-acme-widget-abc1234def0"`,
		`data-testid="arch-repo-stamp"`, // the identity stamp is displayed
		"acme/widget",
		"abc1234def0", // the revision suffix, split past the slug's dash
		"999999999999",
		`href="/architecture/codegraph-acme-widget-abc1234def0"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("landing missing %q", want)
		}
	}
	// Wiki scopes never leak onto the architecture surface.
	if strings.Contains(body, `href="/architecture/wiki-`) {
		t.Error("wiki scopes must not appear on the architecture landing")
	}
}

func TestArchitectureScopeCensusRoutesSearch(t *testing.T) {
	root := t.TempDir()
	scope := "codegraph-acme-widget-abc1234def0"
	archSeedScope(t, root, scope, "acme/widget", 2)
	ts := archServer(t, root)

	code, body := archGet(t, ts, "/architecture/"+scope)
	if code != 200 {
		t.Fatalf("GET scope page = %d body=%s", code, body[:min(len(body), 400)])
	}
	for _, want := range []string{
		`data-testid="arch-census-table"`,
		`data-testid="arch-census-row-module"`,
		`data-testid="arch-census-row-route"`,
		`data-testid="arch-edge-census-table"`,
		`data-testid="arch-edge-census-row-matched-route"`,
		`data-testid="arch-routes-table"`, // the matched-route map
		"route-/api/orders/list",
		`data-testid="arch-scope-repo"`, // the stamped identity, displayed
		`data-testid="arch-scope-revision"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scope page missing %q", want)
		}
	}

	// Search: the route is findable; the hit links the KNOWLEDGE dossier.
	code, body = archGet(t, ts, "/architecture/"+scope+"?q=orders")
	if code != 200 || !strings.Contains(body, `data-testid="arch-entity-table"`) {
		t.Fatalf("search = %d, want the entity table", code)
	}
	if !strings.Contains(body, "/knowledge/"+scope+"/entities/") {
		t.Error("entity hits must link the knowledge dossier (the code graph has no facts; one dossier page serves both)")
	}

	// Search miss: the coverage boundary is stated, not a bare empty.
	code, body = archGet(t, ts, "/architecture/"+scope+"?q=zzznothing")
	if code != 200 || !strings.Contains(body, "a miss is not evidence of absence") {
		t.Error("search miss must carry the coverage-boundary warning (carried over from rig)")
	}

	// Unknown scope: the 404 gate (knowledgeCheckScope drives it).
	code, _ = archGet(t, ts, "/architecture/codegraph-ghost-deadbeefdead")
	if code != 404 {
		t.Fatalf("unknown scope = %d, want 404", code)
	}
}

// TestArchitectureLegacyScopeNamed: a pre-stamping scope renders with the
// honest legacy chip — displayed, never guessed from the folded slug.
func TestArchitectureLegacyScopeNamed(t *testing.T) {
	root := t.TempDir()
	scope := "codegraph-legacy-repo-abc1234def0"
	st, err := store.Open(context.Background(), root, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEntity(context.Background(), model.EntityWrite{
		ID: "e1", Kind: "module", Name: "m",
		Attributes: map[string]string{"source": "wiki"}, // no ingested_repo
		Provenance: archProv("s"),
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	ts := archServer(t, root)
	code, body := archGet(t, ts, "/architecture")
	if code != 200 || !strings.Contains(body, "legacy — unstamped") {
		t.Fatalf("legacy scope must render the unstamped chip (code=%d)", code)
	}
}

// TestArchRevisionSplitsPastSlugDashes pins the suffix split: the slug
// itself carries dashes; the revision is after the LAST one.
func TestArchRevisionSplitsPastSlugDashes(t *testing.T) {
	cases := map[string]string{
		"codegraph-my-org-widgets-0123456789ab": "0123456789ab",
		"codegraph-acme-widget-abc1234def0":     "abc1234def0",
		"codegraph-solo-deadbeefdead":           "deadbeefdead",
	}
	for scope, want := range cases {
		if got := archRevision(scope); got != want {
			t.Errorf("archRevision(%q) = %q, want %q", scope, got, want)
		}
	}
}

// TestArchitectureTempDir sanity guard: seeds really land under root.
func TestArchitectureTempDir(t *testing.T) {
	root := t.TempDir()
	archSeedScope(t, root, "codegraph-x-y-aaaaaaaaaaaa", "x/y", 1)
	if _, err := os.Stat(filepath.Join(root, "codegraph-x-y-aaaaaaaaaaaa.db")); err != nil {
		t.Fatalf("seed scope file: %v", err)
	}
}

// Fleet review round 1, finding 1: the ONLY-codegraph-scopes invariant
// binds BOTH surfaces — a wiki scope reaching /architecture/{scope}
// would render confident nonsense (the "Revision" line splits the scope
// name at the last dash and presents the result as a git revision).
func TestArchitectureScopeRefusesWikiScopes(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(context.Background(), root, "wiki-harmostes")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEntity(context.Background(), model.EntityWrite{
		ID: "e", Kind: "page", Name: "Home", Provenance: archProv("s"),
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	ts := archServer(t, root)

	code, body := archGet(t, ts, "/architecture/wiki-harmostes")
	if code != 404 {
		t.Fatalf("wiki scope on /architecture/{scope} = %d, want 404", code)
	}
	if !strings.Contains(body, "is not a code graph") || !strings.Contains(body, "/knowledge/wiki-harmostes") {
		t.Error("the refusal must name the right surface for a scope that EXISTS (it is knowledge-domain, not missing)")
	}
}

// Fleet review round 1, finding 2: the per-row degrade must actually
// fire — a corrupt scope file renders arch-repo-unavailable, never a
// healthy-looking "legacy — unstamped 0/0" row.
func TestArchitectureCorruptScopeDegrades(t *testing.T) {
	root := t.TempDir()
	archSeedScope(t, root, "codegraph-acme-widget-abc1234def0", "acme/widget", 2)
	if err := os.WriteFile(filepath.Join(root, "codegraph-wedged-111111111111.db"), []byte("this is not sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := archServer(t, root)

	code, body := archGet(t, ts, "/architecture")
	if code != 200 {
		t.Fatalf("GET /architecture = %d (one wedged scope must not fail the page)", code)
	}
	if !strings.Contains(body, `data-testid="arch-repo-unavailable"`) {
		t.Error("the corrupt scope row must carry the unavailable chip — disguised as a legacy graph, an operator would read 'nothing ingested, re-arm'")
	}
	if !strings.Contains(body, "unreadable") {
		t.Error("the degrade chip must name the heal (the knowledgeErrText vocabulary)")
	}
	// ...and the healthy sibling still renders with its stamp.
	if !strings.Contains(body, "acme/widget") {
		t.Error("the healthy sibling must not be blinded by the wedged scope")
	}
}

// TestArchitectureSearchFilters: the scope page search box drives the
// shared search DSL (store.ParseSearchQuery) — filters narrow the hit
// table, generated matches are damped after non-generated ones, and a
// malformed filter is stated on the page (arch-search-error), never
// silently treated as free text.
func TestArchitectureSearchFilters(t *testing.T) {
	root := t.TempDir()
	scope := "codegraph-acme-widget-abc1234def0"
	st, err := store.Open(context.Background(), root, scope)
	if err != nil {
		t.Fatal(err)
	}
	seed := []model.EntityWrite{
		{ID: "e-route", Kind: "route", Name: "/api/orders/list",
			Attributes: map[string]string{"file": "server/routes/orders.js", "line": "8", "language": "javascript", "ingested_repo": "acme/widget"},
			Provenance: archProv("s")},
		{ID: "e-module", Kind: "module", Name: "src",
			Attributes: map[string]string{"file": "server/src/index.js", "line": "1", "language": "javascript", "ingested_repo": "acme/widget"},
			Provenance: archProv("s")},
		{ID: "e-symbol", Kind: "symbol", Name: "listOrders",
			Attributes: map[string]string{"file": "consumer/src/orders.ts", "line": "3", "language": "typescript", "ingested_repo": "acme/widget"},
			Provenance: archProv("s")},
		{ID: "e-gen", Kind: "symbol", Name: "ordersGenerated",
			Attributes: map[string]string{"file": "server/orders.pb.go", "line": "1", "language": "go", "generated": "true", "ingested_repo": "acme/widget"},
			Provenance: archProv("s")},
	}
	for _, e := range seed {
		if err := st.UpsertEntity(context.Background(), e); err != nil {
			t.Fatalf("upsert %s: %v", e.ID, err)
		}
	}
	_ = st.Close()
	ts := archServer(t, root)

	// kind: narrows to the route; the placeholder advertises the DSL.
	code, body := archGet(t, ts, "/architecture/"+scope+"?q=kind:route")
	if code != 200 || !strings.Contains(body, `data-testid="arch-entity-table"`) {
		t.Fatalf("kind:route search = %d, want the entity table", code)
	}
	if !strings.Contains(body, "/api/orders/list") || strings.Contains(body, "listOrders") || strings.Contains(body, "ordersGenerated") {
		t.Errorf("kind:route hit table leaked non-route entities")
	}
	if !strings.Contains(body, `placeholder="Search — text, or kind:route path:services/ language:go generated:false"`) {
		t.Error("search box placeholder must advertise the filter DSL")
	}

	// path: server/ selects the server facts and drops the consumer symbol;
	// the generated row is damped after the non-generated ones.
	code, body = archGet(t, ts, "/architecture/"+scope+"?q=path:server/")
	if code != 200 || !strings.Contains(body, `data-testid="arch-entity-table"`) {
		t.Fatalf("path:server/ search = %d, want the entity table", code)
	}
	genAt := strings.Index(body, "ordersGenerated")
	modAt := strings.Index(body, `>src<`)
	if genAt < 0 || modAt < 0 {
		t.Fatalf("path:server/ must include the server module and the generated file (gen=%d mod=%d)", genAt, modAt)
	}
	if genAt < modAt {
		t.Error("generated match must be damped below the non-generated module")
	}
	if strings.Contains(body, "listOrders") {
		t.Error("path:server/ must not match the consumer/ symbol")
	}

	// language: and generated: filters reach the shared filter match.
	for _, tc := range []struct{ q, want, not string }{
		{"language:typescript", "listOrders", "/api/orders/list"},
		{"generated:true", "ordersGenerated", "listOrders"},
		{"kind:symbol+orders", "ordersGenerated", "/api/orders/list"},
	} {
		code, body = archGet(t, ts, "/architecture/"+scope+"?q="+tc.q)
		if code != 200 || !strings.Contains(body, `data-testid="arch-entity-table"`) {
			t.Fatalf("search %q = %d, want the entity table", tc.q, code)
		}
		if !strings.Contains(body, tc.want) {
			t.Errorf("search %q missing hit %q", tc.q, tc.want)
		}
		if strings.Contains(body, tc.not) {
			t.Errorf("search %q leaked %q", tc.q, tc.not)
		}
	}

	// Malformed filter: stated on the page, supported keys named, no table
	// and no "no matches" claim.
	code, body = archGet(t, ts, "/architecture/"+scope+"?q=bogus:x")
	if code != 200 || !strings.Contains(body, `data-testid="arch-search-error"`) {
		t.Fatalf("bad filter search = %d, want arch-search-error", code)
	}
	for _, want := range []string{"unknown search filter", "kind, path, language, generated"} {
		if !strings.Contains(body, want) {
			t.Errorf("search error missing %q", want)
		}
	}
	if strings.Contains(body, `data-testid="arch-entity-table"`) || strings.Contains(body, `data-testid="arch-search-empty"`) {
		t.Error("a malformed filter must not render a hit table or the no-matches state")
	}
}
