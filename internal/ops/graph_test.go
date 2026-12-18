package ops

// graph_test.go — the SHA-pin contract and the five ops, against the
// real importer writing the real fixture snapshot (the read side can
// only be tested against what the write side actually writes).

import (
	"context"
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
