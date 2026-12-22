package ops

// graph_analytics_test.go — the three graph analytics ops (dead-code,
// cycles, affected): deterministic ordering, kind policy, testsOnly
// classification, truncation boundaries and the refusal paths.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
)

// analyticsFixtureCore builds one scope carrying: an imports 2-cycle
// (pkg-a <-> pkg-b), an imports self-loop (pkg-self), an acyclic tail
// (pkg-c -> pkg-a), a depends_on 2-cycle (svc-x <-> svc-y), several
// unreferenced entities across entry kinds (route/file/module) and
// non-entry kinds (symbol/test), and an affected subtree under src/foo.go.
func analyticsFixtureCore(t *testing.T) *Core {
	t.Helper()
	ents := []model.EntityWrite{
		{ID: "pkg-a", Kind: "module", Name: "a", Attributes: map[string]string{"file": "pkg/a.go"}},
		{ID: "pkg-b", Kind: "module", Name: "b", Attributes: map[string]string{"file": "pkg/b.go"}},
		{ID: "pkg-c", Kind: "module", Name: "c", Attributes: map[string]string{"file": "pkg/c.go"}},
		{ID: "pkg-self", Kind: "module", Name: "self", Attributes: map[string]string{"file": "pkg/self.go"}},
		{ID: "mod-orphan", Kind: "module", Name: "orphan", Attributes: map[string]string{"file": "pkg/orphan.go"}},
		{ID: "leaf-one", Kind: "symbol", Name: "zetaSymbol", Attributes: map[string]string{"file": "pkg/z.go"}},
		{ID: "leaf-two", Kind: "symbol", Name: "alphaSymbol", Attributes: map[string]string{"file": "pkg/a2.go"}},
		{ID: "used-sym", Kind: "symbol", Name: "usedSymbol", Attributes: map[string]string{"file": "pkg/u.go"}},
		{ID: "route-x", Kind: "route", Name: "GET /x", Attributes: map[string]string{"file": "routes/x.go"}},
		{ID: "file-x", Kind: "file", Name: "x.go", Attributes: map[string]string{"file": "pkg/f.go"}},
		{ID: "svc-x", Kind: "service", Name: "svcX", Attributes: map[string]string{"file": "svc/x.go"}},
		{ID: "svc-y", Kind: "service", Name: "svcY", Attributes: map[string]string{"file": "svc/y.go"}},
		{ID: "deep1", Kind: "symbol", Name: "deepOne", Attributes: map[string]string{"file": "src/foo.go", "line": "1"}},
		{ID: "caller1", Kind: "symbol", Name: "callerOne", Attributes: map[string]string{"file": "src/caller1.go"}},
		{ID: "caller2", Kind: "symbol", Name: "callerTwo", Attributes: map[string]string{"file": "src/caller2.go"}},
		{ID: "maintest", Kind: "symbol", Name: "testFoo", Attributes: map[string]string{"file": "src/foo_test.go"}},
		{ID: "t-kind", Kind: "test", Name: "e2eCheck", Attributes: map[string]string{"file": "checks/e2e.py"}},
		{ID: "nonrelated", Kind: "symbol", Name: "nonrelated", Attributes: map[string]string{"file": "src/unrelated.go"}},
	}
	rels := []model.RelationWrite{
		{FromID: "pkg-a", ToID: "pkg-b", Kind: "imports"},
		{FromID: "pkg-b", ToID: "pkg-a", Kind: "imports"},
		{FromID: "pkg-c", ToID: "pkg-a", Kind: "imports"},
		{FromID: "pkg-self", ToID: "pkg-self", Kind: "imports"},
		{FromID: "pkg-a", ToID: "used-sym", Kind: "declares"},
		{FromID: "svc-x", ToID: "svc-y", Kind: "depends_on"},
		{FromID: "svc-y", ToID: "svc-x", Kind: "depends_on"},
		{FromID: "caller1", ToID: "deep1", Kind: "calls"},
		{FromID: "caller2", ToID: "caller1", Kind: "calls"},
		{FromID: "maintest", ToID: "deep1", Kind: "calls"},
		{FromID: "t-kind", ToID: "deep1", Kind: "calls"},
	}
	return syntheticGraphCore(t, ents, rels)
}

func graphEntityIDs(ents []GraphEntity) []string {
	out := make([]string, 0, len(ents))
	for _, e := range ents {
		out = append(out, e.ID)
	}
	return out
}

func equalStringSlices(a, b []string) bool {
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

func TestGraphQueryDeadCode(t *testing.T) {
	core := analyticsFixtureCore(t)
	ctx := context.Background()
	in := GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpDeadCode}

	res, err := core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatalf("dead-code: %v", err)
	}
	got := graphEntityIDs(res.Entities)
	// Unreferenced non-entry entities, sorted by (kind, name, id).
	want := []string{"leaf-two", "caller2", "nonrelated", "maintest", "leaf-one"}
	if !equalStringSlices(got, want) {
		t.Fatalf("dead-code ids = %v, want %v (order: kind, name, id)", got, want)
	}
	for _, e := range res.Entities {
		if e.Reason != "no-incoming-relations" {
			t.Fatalf("dead-code entity %s reason = %q, want no-incoming-relations", e.ID, e.Reason)
		}
	}
	for _, excluded := range []string{"route-x", "file-x", "pkg-c", "mod-orphan", "t-kind"} {
		for _, id := range got {
			if id == excluded {
				t.Fatalf("entry kind %s must be excluded by default", excluded)
			}
		}
	}
	if res.Truncated {
		t.Fatal("dead-code truncated without a limit cut")
	}

	// Determinism: identical JSON bytes on repeat.
	a, _ := json.Marshal(res)
	res2, err := core.GraphQuery(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res2)
	if string(a) != string(b) {
		t.Fatalf("dead-code not deterministic:\n%s\n%s", a, b)
	}

	// A Kinds filter REPLACES the entry-kind policy: unreferenced modules.
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpDeadCode, Kinds: []string{"module"},
	})
	if err != nil {
		t.Fatalf("dead-code kinds=module: %v", err)
	}
	got = graphEntityIDs(res.Entities)
	if !equalStringSlices(got, []string{"pkg-c", "mod-orphan"}) {
		t.Fatalf("dead-code kinds=module ids = %v, want unreferenced modules only (pkg-c, mod-orphan)", got)
	}

	// Limit boundary: one row + truncated.
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpDeadCode, Limit: 1,
	})
	if err != nil {
		t.Fatalf("dead-code limit 1: %v", err)
	}
	if len(res.Entities) != 1 || !res.Truncated {
		t.Fatalf("dead-code limit 1: entities=%d truncated=%v", len(res.Entities), res.Truncated)
	}
}

func TestGraphQueryCycles(t *testing.T) {
	core := analyticsFixtureCore(t)
	ctx := context.Background()

	// Default: the import/dependency family derived from the census —
	// imports cycles + depends_on cycle; the acyclic tail is not a cycle.
	res, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpCycles})
	if err != nil {
		t.Fatalf("cycles: %v", err)
	}
	var got [][]string
	for _, c := range res.Cycles {
		got = append(got, graphEntityIDs(c.Entities))
	}
	want := [][]string{
		{"pkg-a", "pkg-b"},
		{"pkg-self"},
		{"svc-x", "svc-y"},
	}
	if len(got) != len(want) {
		t.Fatalf("cycles = %v, want %v (acyclic edges excluded)", got, want)
	}
	for i := range want {
		if !equalStringSlices(got[i], want[i]) {
			t.Fatalf("cycles[%d] = %v, want %v", i, got[i], want[i])
		}
	}
	if res.Note != "" {
		t.Fatalf("cycles note = %q", res.Note)
	}

	a, _ := json.Marshal(res)
	res2, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpCycles})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res2)
	if string(a) != string(b) {
		t.Fatalf("cycles not deterministic:\n%s\n%s", a, b)
	}

	// Kinds filter respected: imports only drops the depends_on pair.
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpCycles, Kinds: []string{"imports"},
	})
	if err != nil {
		t.Fatalf("cycles kinds=imports: %v", err)
	}
	got = got[:0]
	for _, c := range res.Cycles {
		got = append(got, graphEntityIDs(c.Entities))
	}
	if len(got) != 2 || !equalStringSlices(got[0], []string{"pkg-a", "pkg-b"}) || !equalStringSlices(got[1], []string{"pkg-self"}) {
		t.Fatalf("cycles kinds=imports = %v", got)
	}

	// A kind with no cycles answers empty (not an error).
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpCycles, Kinds: []string{"calls"},
	})
	if err != nil {
		t.Fatalf("cycles kinds=calls: %v", err)
	}
	if len(res.Cycles) != 0 {
		t.Fatalf("cycles kinds=calls = %v, want empty", res.Cycles)
	}
}

func TestGraphQueryCyclesEmptyVocabulary(t *testing.T) {
	// A census with none of the import/dependency candidate kinds gets an
	// honest empty answer with a Note naming the kinds present.
	core := syntheticGraphCore(t,
		[]model.EntityWrite{
			{ID: "route-a", Kind: "route", Name: "GET /a"},
			{ID: "mod-a", Kind: "module", Name: "a"},
		},
		[]model.RelationWrite{{FromID: "route-a", ToID: "mod-a", Kind: "declares"}})
	res, err := core.GraphQuery(context.Background(), GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpCycles,
	})
	if err != nil {
		t.Fatalf("cycles empty vocabulary: %v", err)
	}
	if len(res.Cycles) != 0 {
		t.Fatalf("cycles = %v, want none", res.Cycles)
	}
	if !strings.Contains(res.Note, "no import/dependency relations") || !strings.Contains(res.Note, "declares") {
		t.Fatalf("empty-vocabulary note = %q", res.Note)
	}
}

func TestGraphQueryAffected(t *testing.T) {
	core := analyticsFixtureCore(t)
	ctx := context.Background()

	// Default depth 1: the seed (hops 0) plus its direct reverse peers.
	res, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpAffected, Files: []string{"src/foo.go"},
	})
	if err != nil {
		t.Fatalf("affected: %v", err)
	}
	got := graphEntityIDs(res.Entities)
	want := []string{"deep1", "caller1", "maintest", "t-kind"} // hops 0 then hops 1, id order
	if !equalStringSlices(got, want) {
		t.Fatalf("affected depth 1 ids = %v, want %v", got, want)
	}
	for _, e := range res.Entities {
		if e.ID == "deep1" && e.Hops != 0 {
			t.Fatalf("seed hops = %d, want 0", e.Hops)
		}
		if e.ID != "deep1" && e.Hops != 1 {
			t.Fatalf("reached entity %s hops = %d, want 1", e.ID, e.Hops)
		}
	}
	if len(res.Edges) != 3 {
		t.Fatalf("affected depth 1 edges = %d, want 3 discovery edges", len(res.Edges))
	}

	// depth 2 adds caller2 (via caller1) at hops 2.
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpAffected, Files: []string{"src/foo.go"}, Depth: 2,
	})
	if err != nil {
		t.Fatalf("affected depth 2: %v", err)
	}
	found := false
	for _, e := range res.Entities {
		if e.ID == "caller2" {
			found = true
			if e.Hops != 2 {
				t.Fatalf("caller2 hops = %d, want 2", e.Hops)
			}
		}
	}
	if !found {
		t.Fatalf("affected depth 2 missed caller2: %v", graphEntityIDs(res.Entities))
	}

	// TestsOnly: kind `test` (t-kind) OR the path fallback (`_test.go`).
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpAffected, Files: []string{"src/foo.go"}, TestsOnly: true,
	})
	if err != nil {
		t.Fatalf("affected testsOnly: %v", err)
	}
	got = graphEntityIDs(res.Entities)
	want = []string{"maintest", "t-kind"}
	if !equalStringSlices(got, want) {
		t.Fatalf("affected testsOnly ids = %v, want %v (path fallback + kind test)", got, want)
	}

	// Unknown path: empty answer, not an error.
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpAffected, Files: []string{"nope/missing.go"},
	})
	if err != nil {
		t.Fatalf("affected unknown file: %v", err)
	}
	if len(res.Entities) != 0 || len(res.Edges) != 0 {
		t.Fatalf("affected unknown file = %+v", res)
	}

	// Determinism: identical JSON bytes on repeat.
	resA, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpAffected, Files: []string{"src/foo.go"}, Depth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	ja, _ := json.Marshal(resA)
	resB, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpAffected, Files: []string{"src/foo.go"}, Depth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	jb, _ := json.Marshal(resB)
	if string(ja) != string(jb) {
		t.Fatalf("affected not deterministic:\n%s\n%s", ja, jb)
	}

	// Limit boundary: cap entities + truncated.
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpAffected, Files: []string{"src/foo.go"}, Depth: 2, Limit: 2,
	})
	if err != nil {
		t.Fatalf("affected limit 2: %v", err)
	}
	if len(res.Entities) != 2 || !res.Truncated {
		t.Fatalf("affected limit 2: entities=%d truncated=%v", len(res.Entities), res.Truncated)
	}
}

func TestGraphQueryAffectedRefusals(t *testing.T) {
	core := analyticsFixtureCore(t)
	ctx := context.Background()

	_, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpAffected})
	wantErr(t, nil, err, "affected needs files")
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpAffected, Files: []string{"src/foo.go"}, Depth: 6})
	wantErr(t, nil, err, "depth must be 1..5 for op affected")
}
