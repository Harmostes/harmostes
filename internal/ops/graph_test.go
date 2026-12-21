package ops

// graph_test.go — the SHA-pin contract and the five ops, against the
// real importer writing the real fixture snapshot (the read side can
// only be tested against what the write side actually writes).

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"os"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

const (
	graphTestRepo = "acme/widget"
	graphTestSHA  = "abc1234def0" // the fixture receipt's git.commit
)

// graphTestCore imports the vendored snapshot fixture as repo
// acme/widget@abc1234def0 and returns a knowledge-enabled Core over it.
func graphTestCore(t *testing.T) *Core {
	return graphTestCoreRepo(t, graphTestRepo)
}

// graphTestCoreRepo is the fixture import under an arbitrary canonical
// identity (the collision test needs the reviewer's exact fold pair).
func graphTestCoreRepo(t *testing.T, repo string) *Core {
	t.Helper()
	dir := t.TempDir()
	snapDir := filepath.Join("..", "knowledge", "codegraph", "testdata", "snapshot")
	snap, err := codegraph.LoadSnapshotDir(snapDir)
	if err != nil {
		t.Fatalf("load fixture snapshot: %v", err)
	}
	st, err := store.Open(context.Background(), dir, codegraph.ScopeFor(repo, graphTestSHA))
	if err != nil {
		t.Fatalf("open scope: %v", err)
	}
	if _, err := codegraph.Import(context.Background(), st, snap, model.Provenance{Attempt: "att-fixture", Node: "snapshot"}, repo); err != nil {
		t.Fatalf("import fixture: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return NewWithClientAndKnowledge(nil, "test", nil, dir)
}

func wantErr(t *testing.T, res *GraphQueryResult, err error, substr string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), substr) {
		t.Fatalf("want refusal containing %q, got res=%v err=%v", substr, res, err)
	}
}

func TestGraphQueryRefusals(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()

	// No store root — the loud operator-facing error.
	bare := NewWithClient(nil, "test", nil)
	_, err := bare.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA})
	wantErr(t, nil, err, "HARMOSTES_KNOWLEDGE_DIR")

	// No repo.
	_, err = core.GraphQuery(ctx, GraphQueryInput{SHA: graphTestSHA})
	wantErr(t, nil, err, "repo is required")

	// Unarmed + no pin: the store never picks a revision.
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo})
	wantErr(t, nil, err, "pin the revision")

	// Unknown revision: refusal LISTS the ingested revisions —
	// indistinguishable-from-missing is not good enough.
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: "ffffffffffff"})
	wantErr(t, nil, err, "abc1234def0")

	// Armed pin + caller pin of another revision: mismatch.
	t.Setenv("RIG_EXPECTED_SHA", "ffffffffffff")
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA})
	wantErr(t, nil, err, "sha_state=mismatch")

	// Armed + require + no caller pin: unchecked.
	t.Setenv("RIG_REQUIRE_SHA", "1")
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo})
	wantErr(t, nil, err, "sha_state=unchecked")
	t.Setenv("RIG_REQUIRE_SHA", "")

	// Short and non-hex pins (armed pin unset first — the mismatch
	// refusal from the previous case would mask these).
	t.Setenv("RIG_EXPECTED_SHA", "") // t.Restore re-arms nothing; empty = unarmed
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: "abc"})
	wantErr(t, nil, err, "pin floor")
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: "zzzzzzzzzzzz"})
	wantErr(t, nil, err, "not hex")

	// Bad op and out-of-range limit.
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: "trace"})
	wantErr(t, nil, err, "unknown op")
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Limit: 500})
	wantErr(t, nil, err, "1..200")

	// Ops that need a target refuse without one.
	for _, op := range []string{GraphOpEntity, GraphOpDeps, GraphOpSearch} {
		_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: op})
		wantErr(t, nil, err, "target")
	}
}

func TestGraphQueryPinContract(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()

	// Armed pin, caller omits sha: the armed revision is served.
	t.Setenv("RIG_EXPECTED_SHA", graphTestSHA)
	res, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, Op: GraphOpOverview})
	if err != nil {
		t.Fatalf("armed pin supplies the revision: %v", err)
	}
	if res.Revision != graphTestSHA || res.Scope != codegraph.ScopeFor(graphTestRepo, graphTestSHA) {
		t.Fatalf("served %s@%s, want the armed revision's scope", res.Revision, res.Scope)
	}

	// Caller pin folds to the ingested identity (production shape: the
	// receipt carries the full commit; the pin may carry it too) — same
	// scope, served.
	if _, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA}); err != nil {
		t.Fatalf("exact pin must serve: %v", err)
	}

	// A LONGER pin folding PAST the ingested identity is another
	// identity: refusal WITH the available list, never a best-effort
	// serve (the fixture's synthetic short commit makes this visible —
	// production receipts are 40-hex and the fold is exact).
	t.Setenv("RIG_REQUIRE_SHA", "")
	if _, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: "abc1234def0aaaaaaaaaaaaaaaaaaaaaaaaaaaa"}); err == nil || !strings.Contains(err.Error(), "ingested revisions: abc1234def0") {
		t.Fatalf("over-long pin must refuse with the available list, got %v", err)
	}
}

func TestGraphQueryOverview(t *testing.T) {
	core := graphTestCore(t)
	res, err := core.GraphQuery(context.Background(), GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA,
	})
	if err != nil {
		t.Fatalf("overview: %v", err)
	}
	if res.Revision != graphTestSHA {
		t.Fatalf("revision %s, want the folded identity %s", res.Revision, graphTestSHA)
	}
	if len(res.KindCounts) == 0 {
		t.Fatal("overview must carry the kind census")
	}
	if res.KindCounts["module"] < 1 || res.KindCounts["route"] < 1 {
		t.Fatalf("kind census %v lacks the fixture's modules/routes", res.KindCounts)
	}
	if len(res.RelationKindCounts) == 0 {
		t.Fatal("overview must carry the relation census")
	}
}

func TestGraphQuerySearchEntityDeps(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()

	// search: FTS over names — the route is findable by its path.
	res, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpSearch, Target: "orders"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	found := false
	for _, e := range res.Entities {
		if strings.Contains(e.Name, "/api/orders/list") {
			found = true
		}
	}
	if !found {
		t.Fatalf("search %q did not surface the route (got %d rows)", "orders", len(res.Entities))
	}

	// entity by exact name: dossier + outgoing edges.
	res, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpEntity, Target: "/api/orders/list"})
	if err != nil {
		t.Fatalf("entity: %v", err)
	}
	if res.Entity == nil || res.Entity.Kind != "route" {
		t.Fatalf("entity resolved %+v, want the route", res.Entity)
	}
	if len(res.Edges) == 0 {
		t.Fatal("the route's dossier must carry its edges")
	}

	// deps reverse on the declared module: the route's edge arrives.
	res, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpDeps, Target: "src", Reverse: true})
	if err != nil {
		t.Fatalf("deps reverse: %v", err)
	}
	if res.Entity == nil || len(res.Edges) == 0 {
		t.Fatalf("reverse deps on %q = %+v edges, want the inbound route edge", "src", res.Edges)
	}

	// routes: the fixture carries exactly one matched-route edge.
	res, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpRoutes})
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	for _, e := range res.Edges {
		if e.Kind != "matched-route" {
			t.Fatalf("routes returned kind %q, want only matched-route", e.Kind)
		}
	}

	// entity miss names the near matches.
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpEntity, Target: "nonexistent-thing"})
	wantErr(t, nil, err, "op=search finds ids")
}

// TestGraphQueryPinEnvIsReadAtCallTime: the pin is a per-call property —
// arming between calls changes behavior (a long-lived MCP server must
// not cache the armed state).
func TestGraphQueryPinEnvIsReadAtCallTime(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()
	if _, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA}); err != nil {
		t.Fatalf("unarmed query: %v", err)
	}
	t.Setenv("RIG_EXPECTED_SHA", "ffffffffffff")
	_, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA})
	wantErr(t, nil, err, "sha_state=mismatch")
}

// Fleet review: the slug-fold collision guard. `my/org-widgets` and
// `my-org/widgets` fold to the same scope NAME — a colliding caller must
// get a refusal naming the foreign identity, never a foreign graph with
// satisfied-looking provenance.
func TestGraphQuerySlugCollisionRefuses(t *testing.T) {
	// The reviewer's exact fold pair: my-org/widgets and my/org-widgets
	// both fold to the scope slug my-org-widgets.
	core := graphTestCoreRepo(t, "my-org/widgets")
	res, err := core.GraphQuery(context.Background(), GraphQueryInput{
		Repo: "my/org-widgets",
		SHA:  graphTestSHA,
	})
	wantErr(t, res, err, `is the graph of repo "my-org/widgets"`)
}

// Legacy scopes (pre-stamping) fail closed: an unstamped scope cannot
// prove whose graph it is.
func TestGraphQueryUnstampedScopeRefuses(t *testing.T) {
	// Hand-build a scope the importer never touched.
	dir := t.TempDir()
	st, err := store.Open(context.Background(), dir, codegraph.ScopeFor("legacy/repo", graphTestSHA))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEntity(context.Background(), model.EntityWrite{
		ID: "e1", Kind: "module", Name: "m", Attributes: map[string]string{"source": "wiki"},
		Provenance: model.Provenance{Attempt: "att", Node: "n", InputSHA: "s", At: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)},
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	core := NewWithClientAndKnowledge(nil, "test", nil, dir)
	_, err = core.GraphQuery(context.Background(), GraphQueryInput{Repo: "legacy/repo", SHA: graphTestSHA})
	wantErr(t, nil, err, "predates identity stamping")
}

// Fleet review follow-on: open failures other than missing surface the
// ACTUAL failure — never the "not ingested, run the workflow" guidance.
func TestGraphQueryOpenFailureSurfaces(t *testing.T) {
	dir := t.TempDir()
	// A DIRECTORY at the scope path: Scopes-style listing would not see
	// it, but the Stat-first guard must route the failure honestly.
	if err := os.MkdirAll(filepath.Join(dir, codegraph.ScopeFor("acme/widget", graphTestSHA)+".db"), 0o755); err != nil {
		t.Fatal(err)
	}
	core := NewWithClientAndKnowledge(nil, "test", nil, dir)
	_, err := core.GraphQuery(context.Background(), GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA})
	if err == nil || strings.Contains(err.Error(), "run the code-graph workflow") || strings.Contains(err.Error(), "ingested revisions") {
		t.Fatalf("open failure must surface as itself, not the missing-scope guidance: %v", err)
	}
	wantErr(t, nil, err, "cannot be opened")
}

// KS-8 review: the arming is repo-scoped — RIG_EXPECTED_SHA governs only
// RIG_EXPECTED_REPO's queries. An armed review session must not dead-end
// cross-repo reach: other repos fall back to caller-pin-required, and
// cross-repo pins are served (identity still verified).
func TestGraphQueryArmingIsRepoScoped(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()
	// Armed for a DIFFERENT repo (the review session's shape) — the
	// armed sha is whatever that review saw; it must not govern here.
	t.Setenv("RIG_EXPECTED_SHA", "ffffffffffff")
	t.Setenv("RIG_EXPECTED_REPO", "other/repo")

	// Cross-repo, caller pins: SERVED (the arming does not govern).
	res, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA})
	if err != nil {
		t.Fatalf("cross-repo pinned query under a foreign arming must serve: %v", err)
	}
	if res.Revision != graphTestSHA {
		t.Fatalf("served %s, want the pinned revision", res.Revision)
	}

	// Cross-repo, no pin: unarmed semantics (pin required) — not the
	// armed pin, not a mismatch refusal.
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo})
	wantErr(t, nil, err, "pin the revision")

	// The armed repo itself: the arming governs (mismatch on a foreign
	// pin, armed serve on omission). The armed sha is the reviewed one —
	// the ingested revision.
	t.Setenv("RIG_EXPECTED_SHA", graphTestSHA)
	t.Setenv("RIG_EXPECTED_REPO", graphTestRepo)
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: "ffffffffffff"})
	wantErr(t, nil, err, "sha_state=mismatch")
	_ = err
	t.Setenv("RIG_REQUIRE_SHA", "1")
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo})
	wantErr(t, nil, err, "sha_state=unchecked")
	t.Setenv("RIG_REQUIRE_SHA", "")
	if _, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo}); err != nil {
		t.Fatalf("armed repo omission must serve the armed revision: %v", err)
	}
}

// Fixture identities (the importer's own content-hash ids for the
// vendored snapshot fixture):
//
//	5a91f0d2… server module "src"   ← declared by the server route, depended on by the service
//	54f0a328… consumer module "src" ← declared by the client route
//	2a2a9178… server route  "/api/orders/list" (role=server)
//	7dbc6d76… client route  "/api/orders/list" (role=client) — matched-route → 2a2a9178, declares → 54f0a328
//	93a081dc… service "consumer" — depends_on → 5a91f0d2
//	b1e0c0de… symbol "listOrdersThroughHelper" (isolated: no edges)
const (
	fixtureServerModule   = "5a91f0d2c29a914dcf2dff3e828df834"
	fixtureConsumerModule = "54f0a328fd1891d48159b94f91541c75"
	fixtureServerRoute    = "2a2a91789efbf3a7e13fc413aa8ba909"
	fixtureClientRoute    = "7dbc6d76cc81f49ec323112107565d06"
	fixtureSymbol         = "b1e0c0de000000000000000000000001"
	fixtureService        = "93a081dc80c2b3cc331d876d1fa3a485"
)

func graphIDs(es []GraphEntity) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.ID)
	}
	return out
}

func graphEdgeKeys(edges []GraphEdge) []string {
	out := make([]string, 0, len(edges))
	for _, e := range edges {
		out = append(out, e.From+"--"+e.Kind+"-->"+e.To)
	}
	return out
}

func TestGraphQueryCallersCallees(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()
	base := GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA}

	// callers of the server route: the client route's matched-route edge.
	in := base
	in.Op, in.Target = GraphOpCallers, fixtureServerRoute
	res, err := core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatalf("callers: %v", err)
	}
	if res.Entity == nil || res.Entity.ID != fixtureServerRoute {
		t.Fatalf("callers entity = %+v, want the server route", res.Entity)
	}
	if got, want := graphEdgeKeys(res.Edges), []string{fixtureClientRoute + "--matched-route-->" + fixtureServerRoute}; !equalStrings(got, want) {
		t.Fatalf("callers edges = %v, want %v", got, want)
	}
	if got := graphIDs(res.Entities); !equalStrings(got, []string{fixtureClientRoute}) {
		t.Fatalf("callers entities = %v, want the client route", got)
	}

	// callees of the client route: declares → consumer module + matched-route → server route.
	in.Op, in.Target = GraphOpCallees, fixtureClientRoute
	res, err = core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatalf("callees: %v", err)
	}
	if len(res.Edges) != 2 {
		t.Fatalf("callees edges = %v, want 2", graphEdgeKeys(res.Edges))
	}
	if got := graphIDs(res.Entities); !equalStrings(got, []string{fixtureServerRoute, fixtureConsumerModule}) {
		t.Fatalf("callees entities = %v, want the two endpoints sorted by id", got)
	}

	// callees with an edge-kind allowlist (/case-insensitive).
	in = base
	in.Op, in.Target, in.Kinds = GraphOpCallees, fixtureClientRoute, []string{"DECLARES"}
	res, err = core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatalf("callees kind filter: %v", err)
	}
	if got, want := graphEdgeKeys(res.Edges), []string{fixtureClientRoute + "--declares-->" + fixtureConsumerModule}; !equalStrings(got, want) {
		t.Fatalf("callees kind filter edges = %v, want %v", got, want)
	}
	if got := graphIDs(res.Entities); !equalStrings(got, []string{fixtureConsumerModule}) {
		t.Fatalf("callees kind filter entities = %v, want only the kept endpoint", got)
	}

	// A kind nothing matches answers empty, not an error.
	in.Kinds = []string{"calls"}
	res, err = core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatalf("unknown kind filter: %v", err)
	}
	if len(res.Edges) != 0 || len(res.Entities) != 0 {
		t.Fatalf("unknown kind filter = %v / %v, want empty", graphEdgeKeys(res.Edges), graphIDs(res.Entities))
	}

	// limit caps the edge rows and marks truncation; neighbours follow the kept rows.
	in = base
	in.Op, in.Target, in.Limit = GraphOpCallees, fixtureClientRoute, 1
	res, err = core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatalf("callees limit: %v", err)
	}
	if len(res.Edges) != 1 || !res.Truncated {
		t.Fatalf("callees limit 1 = %d edges truncated=%v, want 1 + truncated", len(res.Edges), res.Truncated)
	}
	if len(res.Entities) != 1 {
		t.Fatalf("neighbours = %v, want exactly the kept edge's endpoint", graphIDs(res.Entities))
	}

	// Isolated symbol: empty neighbours, no error.
	in = base
	in.Op, in.Target = GraphOpCallers, fixtureSymbol
	res, err = core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatalf("isolated callers: %v", err)
	}
	if len(res.Edges) != 0 || len(res.Entities) != 0 {
		t.Fatalf("isolated callers = %v / %v, want empty", graphEdgeKeys(res.Edges), graphIDs(res.Entities))
	}

	// Missing target refuses.
	for _, op := range []string{GraphOpCallers, GraphOpCallees, GraphOpImpact, GraphOpPath, GraphOpImplementations} {
		if _, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: op}); err == nil || !strings.Contains(err.Error(), "target") {
			t.Fatalf("%s without target: want a target refusal, got %v", op, err)
		}
	}
}

func TestGraphQueryImpact(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()

	// depth 1 on the server module: the server route (declares) and the service (depends_on).
	res, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpImpact,
		Target: fixtureServerModule, Depth: 1,
	})
	if err != nil {
		t.Fatalf("impact depth 1: %v", err)
	}
	if res.Entity == nil || res.Entity.ID != fixtureServerModule {
		t.Fatalf("impact target = %+v, want the server module", res.Entity)
	}
	gotIDs := graphIDs(res.Entities)
	if !equalStrings(gotIDs, []string{fixtureServerRoute, fixtureService}) {
		t.Fatalf("impact depth 1 entities = %v, want route + service at hops 1", gotIDs)
	}
	for _, e := range res.Entities {
		if e.Hops != 1 {
			t.Fatalf("entity %s hops = %d, want 1", e.Name, e.Hops)
		}
	}
	wantEdges := []string{
		fixtureServerRoute + "--declares-->" + fixtureServerModule,
		fixtureService + "--depends_on-->" + fixtureServerModule,
	}
	if got := graphEdgeKeys(res.Edges); !equalStrings(got, wantEdges) {
		t.Fatalf("impact depth 1 edges = %v, want %v", got, wantEdges)
	}

	// Default depth is 2: the client route reaches the server module through the server route.
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpImpact, Target: fixtureServerModule,
	})
	if err != nil {
		t.Fatalf("impact default depth: %v", err)
	}
	gotIDs = graphIDs(res.Entities)
	if !equalStrings(gotIDs, []string{fixtureServerRoute, fixtureService, fixtureClientRoute}) {
		t.Fatalf("impact default depth entities = %v, want hops order route, service, client route", gotIDs)
	}
	if res.Entities[2].Hops != 2 {
		t.Fatalf("client route hops = %d, want 2", res.Entities[2].Hops)
	}
	// The discovery edge into the client route is the matched-route edge.
	foundMatched := false
	for _, e := range res.Edges {
		if e.From == fixtureClientRoute && e.To == fixtureServerRoute && e.Kind == "matched-route" {
			foundMatched = true
		}
	}
	if !foundMatched {
		t.Fatalf("impact depth 2 edges = %v, want the matched-route discovery edge", graphEdgeKeys(res.Edges))
	}

	// depth 3 finds nothing new (the graph ends there).
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpImpact, Target: fixtureServerModule, Depth: 3,
	})
	if err != nil {
		t.Fatalf("impact depth 3: %v", err)
	}
	if len(res.Entities) != 3 {
		t.Fatalf("impact depth 3 entities = %d, want 3 (same as depth 2)", len(res.Entities))
	}

	// Kind filter: only depends_on edges walk the reverse graph.
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpImpact,
		Target: fixtureServerModule, Depth: 2, Kinds: []string{"depends_on"},
	})
	if err != nil {
		t.Fatalf("impact kind filter: %v", err)
	}
	if gotIDs = graphIDs(res.Entities); !equalStrings(gotIDs, []string{fixtureService}) {
		t.Fatalf("impact kind filter entities = %v, want only the service", gotIDs)
	}

	// Depth out of range refuses.
	for _, d := range []int{-1, 6} {
		_, err = core.GraphQuery(ctx, GraphQueryInput{
			Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpImpact, Target: fixtureServerModule, Depth: d,
		})
		wantErr(t, nil, err, "depth must be 1..5")
	}

	// limit caps affected entities and marks truncation.
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpImpact, Target: fixtureServerModule, Depth: 2, Limit: 1,
	})
	if err != nil {
		t.Fatalf("impact limit: %v", err)
	}
	if len(res.Entities) != 1 || !res.Truncated {
		t.Fatalf("impact limit 1 = %d entities truncated=%v, want 1 + truncated", len(res.Entities), res.Truncated)
	}
	if len(res.Edges) != 1 {
		t.Fatalf("impact limit 1 edges = %v, want the one discovery edge", graphEdgeKeys(res.Edges))
	}

	// Determinism: the identical query yields identical JSON bytes.
	a, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpImpact, Target: fixtureServerModule})
	if err != nil {
		t.Fatal(err)
	}
	b, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpImpact, Target: fixtureServerModule})
	if err != nil {
		t.Fatal(err)
	}
	if !sameJSON(t, a, b) {
		t.Fatal("impact answer is not deterministic")
	}
}

func TestGraphQueryPath(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()
	base := GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpPath}

	// Two-hop path: client route → server route (matched-route) → server module (declares).
	in := base
	in.Target, in.To = fixtureClientRoute, fixtureServerModule
	res, err := core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatalf("path: %v", err)
	}
	wantSteps := []GraphStep{
		{From: fixtureClientRoute, To: fixtureServerRoute, Kind: "matched-route"},
		{From: fixtureServerRoute, To: fixtureServerModule, Kind: "declares"},
	}
	if len(res.Steps) != len(wantSteps) {
		t.Fatalf("path steps = %+v, want %+v", res.Steps, wantSteps)
	}
	for i := range wantSteps {
		if res.Steps[i] != wantSteps[i] {
			t.Fatalf("path step %d = %+v, want %+v", i, res.Steps[i], wantSteps[i])
		}
	}
	if got, want := graphIDs(res.Entities), []string{fixtureClientRoute, fixtureServerRoute, fixtureServerModule}; !equalStrings(got, want) {
		t.Fatalf("path entities = %v, want the path nodes in order %v", got, want)
	}
	if res.Note != "" {
		t.Fatalf("path note = %q, want none", res.Note)
	}

	// One-hop direct path resolves by name too (the client route by its file-unique id).
	in = base
	in.Target, in.To = fixtureClientRoute, fixtureServerRoute
	res, err = core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatalf("path direct: %v", err)
	}
	if len(res.Steps) != 1 || res.Steps[0].Kind != "matched-route" {
		t.Fatalf("path direct steps = %+v, want one matched-route step", res.Steps)
	}

	// Kind filter excludes the only route: honest empty path with a note naming the kinds.
	in = base
	in.Target, in.To, in.Kinds = fixtureClientRoute, fixtureServerModule, []string{"declares"}
	res, err = core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatalf("path kind filter: %v", err)
	}
	if len(res.Steps) != 0 || len(res.Entities) != 0 {
		t.Fatalf("path kind filter = %+v / %v, want empty", res.Steps, graphIDs(res.Entities))
	}
	if !strings.Contains(res.Note, "no directed path") || !strings.Contains(res.Note, "declares") {
		t.Fatalf("path kind filter note = %q, want the honest no-path note naming the searched kinds", res.Note)
	}

	// Same entity: empty path with a note, not an error.
	in = base
	in.Target, in.To = fixtureServerRoute, fixtureServerRoute
	res, err = core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatalf("path same entity: %v", err)
	}
	if len(res.Steps) != 0 || len(res.Entities) != 1 || res.Entities[0].ID != fixtureServerRoute {
		t.Fatalf("path same entity = %+v / %v, want the entity and no steps", res.Steps, graphIDs(res.Entities))
	}
	if !strings.Contains(res.Note, "both ends") {
		t.Fatalf("path same entity note = %q", res.Note)
	}

	// Missing destination refuses.
	if _, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpPath, Target: fixtureClientRoute}); err == nil || !strings.Contains(err.Error(), "destination") {
		t.Fatalf("path without to: want a destination refusal, got %v", err)
	}
	// Unknown destination refuses with near matches (resolved like any target).
	if _, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpPath, Target: fixtureClientRoute, To: "orders"}); err == nil || !strings.Contains(err.Error(), "op=search finds ids") {
		t.Fatalf("path unknown destination: want the resolution refusal, got %v", err)
	}

	// Determinism.
	in = base
	in.Target, in.To = fixtureClientRoute, fixtureServerModule
	a, err := core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	b, err := core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if !sameJSON(t, a, b) {
		t.Fatal("path answer is not deterministic")
	}
}

func TestGraphQueryImplementationsVocabularyAbsent(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()

	// The fixture snapshot carries declares/depends_on/matched-route only —
	// implementations answers empty with the vocabulary note, never a
	// fabricated match.
	res, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpImplementations, Target: fixtureServerRoute,
	})
	if err != nil {
		t.Fatalf("implementations: %v", err)
	}
	if res.Entity == nil || res.Entity.ID != fixtureServerRoute {
		t.Fatalf("implementations entity = %+v, want the resolved target", res.Entity)
	}
	if len(res.Entities) != 0 || len(res.Edges) != 0 {
		t.Fatalf("implementations without type relations = %v / %v, want empty", graphIDs(res.Entities), graphEdgeKeys(res.Edges))
	}
	for _, want := range []string{"no implements/extends/overrides", "declares", "matched-route"} {
		if !strings.Contains(res.Note, want) {
			t.Fatalf("implementations note = %q, want it to name %q", res.Note, want)
		}
	}

	// A bad target still refuses before the vocabulary note.
	_, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpImplementations, Target: "definitely-not-an-entity",
	})
	wantErr(t, nil, err, "op=search finds ids")
}

func TestGraphQueryImplementationsPositive(t *testing.T) {
	// A scope whose vocabulary carries implements relations: both
	// directions resolve (a struct → its interface, an interface ← its
	// implementations), kind-filterable.
	const (
		repo  = "acme/impl"
		iface = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		impl  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		other = "cccccccccccccccccccccccccccccccc"
	)
	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, dir, codegraph.ScopeFor(repo, graphTestSHA))
	if err != nil {
		t.Fatal(err)
	}
	prov := model.Provenance{Attempt: "att-impl", Node: "snapshot", InputSHA: "facts", At: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)}
	ent := func(id, name string) model.EntityWrite {
		return model.EntityWrite{ID: id, Kind: "symbol", Name: name,
			Attributes: map[string]string{"ingested_repo": repo, "file": name + ".go", "line": "3"},
			Provenance: prov}
	}
	if err := st.ApplyBatch(ctx,
		[]model.EntityWrite{ent(iface, "Store"), ent(impl, "SqliteStore"), ent(other, "Other")},
		[]model.RelationWrite{{FromID: impl, ToID: iface, Kind: "implements", Provenance: prov}},
	); err != nil {
		t.Fatalf("apply batch: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	core := NewWithClientAndKnowledge(nil, "test", nil, dir)

	// On the interface: the incoming implements edge.
	res, err := core.GraphQuery(ctx, GraphQueryInput{Repo: repo, SHA: graphTestSHA, Op: GraphOpImplementations, Target: "Store"})
	if err != nil {
		t.Fatalf("implementations on interface: %v", err)
	}
	if got, want := graphIDs(res.Entities), []string{impl}; !equalStrings(got, want) {
		t.Fatalf("implementations of Store = %v, want %v", got, want)
	}
	if got, want := graphEdgeKeys(res.Edges), []string{impl + "--implements-->" + iface}; !equalStrings(got, want) {
		t.Fatalf("implementations edges = %v, want %v", got, want)
	}
	if res.Note != "" {
		t.Fatalf("implementations note = %q, want none", res.Note)
	}

	// On the implementer: the same edge, outgoing, resolves to the interface.
	res, err = core.GraphQuery(ctx, GraphQueryInput{Repo: repo, SHA: graphTestSHA, Op: GraphOpImplementations, Target: "SqliteStore"})
	if err != nil {
		t.Fatalf("implementations on implementer: %v", err)
	}
	if got, want := graphIDs(res.Entities), []string{iface}; !equalStrings(got, want) {
		t.Fatalf("implementations of SqliteStore = %v, want %v", got, want)
	}

	// A kinds filter that excludes the type relations answers empty + note.
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: repo, SHA: graphTestSHA, Op: GraphOpImplementations, Target: "Store", Kinds: []string{"calls"},
	})
	if err != nil {
		t.Fatalf("implementations kind filter: %v", err)
	}
	if len(res.Entities) != 0 || len(res.Edges) != 0 {
		t.Fatalf("implementations kind filter = %v / %v, want empty", graphIDs(res.Entities), graphEdgeKeys(res.Edges))
	}
	if !strings.Contains(res.Note, "kinds filter") {
		t.Fatalf("implementations kind filter note = %q", res.Note)
	}

	// The unrelated entity has no type relations at all.
	res, err = core.GraphQuery(ctx, GraphQueryInput{Repo: repo, SHA: graphTestSHA, Op: GraphOpImplementations, Target: "Other"})
	if err != nil {
		t.Fatalf("implementations on unrelated entity: %v", err)
	}
	if len(res.Entities) != 0 || len(res.Edges) != 0 {
		t.Fatalf("implementations of Other = %v / %v, want empty", graphIDs(res.Entities), graphEdgeKeys(res.Edges))
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sameJSON(t *testing.T, a, b any) bool {
	t.Helper()
	ab, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	bb, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(ab) == string(bb)
}
