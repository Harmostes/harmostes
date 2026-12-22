package ops

// graph_context_test.go — the bounded context dossier (op=context):
// deterministic grouping/ordering, depth expansion, kind filtering, the
// exact character-budget boundary, and the subject-overruns-budget path.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

const contextTestSubject = "sub-orders"

// syntheticGraphCore writes a scope straight through the store (stamped
// with the repo identity, like the importer does) so the read ops can
// be driven with shapes the vendored snapshot does not carry.
func syntheticGraphCore(t *testing.T, ents []model.EntityWrite, rels []model.RelationWrite) *Core {
	t.Helper()
	dir := t.TempDir()
	prov := model.Provenance{
		Attempt:  "att-fixture",
		Node:     "snapshot",
		InputSHA: "fixture",
		At:       time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
	}
	scope, err := store.Open(context.Background(), dir, codegraph.ScopeFor(graphTestRepo, graphTestSHA))
	if err != nil {
		t.Fatalf("open scope: %v", err)
	}
	for _, e := range ents {
		if e.Attributes == nil {
			e.Attributes = map[string]string{}
		}
		e.Attributes["ingested_repo"] = graphTestRepo
		e.Provenance = prov
		if err := scope.UpsertEntity(context.Background(), e); err != nil {
			t.Fatalf("upsert entity %s: %v", e.ID, err)
		}
	}
	for _, r := range rels {
		r.Provenance = prov
		if err := scope.UpsertRelation(context.Background(), r); err != nil {
			t.Fatalf("upsert relation %s->%s: %v", r.FromID, r.ToID, err)
		}
	}
	if err := scope.Close(); err != nil {
		t.Fatal(err)
	}
	return NewWithClientAndKnowledge(nil, "test", nil, dir)
}

// contextFixtureCore is the neighbourhood fixture: one subject, one
// incoming `declares` route, eight non-generated `calls` peers, one
// generated peer whose name sorts FIRST alphabetically (so damping, not
// name order, must put it last), and a second hop (sym-02 -> sym-far).
func contextFixtureCore(t *testing.T) *Core {
	t.Helper()
	ents := []model.EntityWrite{
		{ID: contextTestSubject, Kind: "service", Name: "orders-service",
			Attributes: map[string]string{"file": "services/orders/main.go", "line": "10"}},
		{ID: "route-orders", Kind: "route", Name: "GET /orders",
			Attributes: map[string]string{"file": "services/orders/routes.go", "line": "22"}},
	}
	rels := []model.RelationWrite{
		{FromID: "route-orders", ToID: contextTestSubject, Kind: "declares"},
	}
	for i := 2; i <= 9; i++ {
		id := fmt.Sprintf("sym-%02d", i)
		ents = append(ents, model.EntityWrite{
			ID: id, Kind: "symbol", Name: fmt.Sprintf("handler%02d", i),
			Attributes: map[string]string{"file": fmt.Sprintf("services/orders/handler%02d.go", i), "line": "1"},
		})
		rels = append(rels, model.RelationWrite{FromID: contextTestSubject, ToID: id, Kind: "calls"})
	}
	ents = append(ents, model.EntityWrite{
		ID: "sym-gen", Kind: "symbol", Name: "aaa-generated",
		Attributes: map[string]string{"file": "services/orders/zz_generated.go", "generated": "true"},
	})
	rels = append(rels, model.RelationWrite{FromID: contextTestSubject, ToID: "sym-gen", Kind: "calls"})
	ents = append(ents, model.EntityWrite{
		ID: "sym-far", Kind: "symbol", Name: "farHelper",
		Attributes: map[string]string{"file": "services/orders/far.go"},
	})
	rels = append(rels, model.RelationWrite{FromID: "sym-02", ToID: "sym-far", Kind: "calls"})
	return syntheticGraphCore(t, ents, rels)
}

func contextGroup(t *testing.T, gc *GraphContext, dir, kind string) *ContextGroup {
	t.Helper()
	for i := range gc.Groups {
		if gc.Groups[i].Direction == dir && gc.Groups[i].Kind == kind {
			return &gc.Groups[i]
		}
	}
	t.Fatalf("context group (%s,%s) missing; groups=%+v", dir, kind, gc.Groups)
	return nil
}

func contextEntityCount(gc *GraphContext) int {
	n := 0
	for _, g := range gc.Groups {
		n += len(g.Entities)
	}
	return n
}

func TestGraphQueryContextDossier(t *testing.T) {
	core := contextFixtureCore(t)
	ctx := context.Background()

	res, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext, Target: "orders-service",
	})
	if err != nil {
		t.Fatalf("context by exact name: %v", err)
	}
	gc := res.Context
	if gc == nil {
		t.Fatal("context payload missing")
	}
	if gc.Subject == nil || gc.Subject.ID != contextTestSubject || gc.Subject.File != "services/orders/main.go" {
		t.Fatalf("subject = %+v", gc.Subject)
	}
	if gc.Depth != graphContextDepthDefault || gc.Budget != graphContextBudgetDefault {
		t.Fatalf("depth=%d budget=%d, want defaults %d/%d", gc.Depth, gc.Budget, graphContextDepthDefault, graphContextBudgetDefault)
	}
	if gc.Truncated || gc.UsedChars == 0 || gc.UsedChars > gc.Budget {
		t.Fatalf("used=%d budget=%d truncated=%v", gc.UsedChars, gc.Budget, gc.Truncated)
	}
	// Groups ordered by (direction, kind): in/declares before out/calls.
	if len(gc.Groups) != 2 || gc.Groups[0].Direction != "in" || gc.Groups[0].Kind != "declares" ||
		gc.Groups[1].Direction != "out" || gc.Groups[1].Kind != "calls" {
		t.Fatalf("groups = %+v, want in/declares then out/calls", gc.Groups)
	}
	declares := contextGroup(t, gc, "in", "declares")
	if len(declares.Entities) != 1 || declares.Entities[0].ID != "route-orders" || len(declares.Edges) != 1 {
		t.Fatalf("declares group = %+v", declares)
	}
	calls := contextGroup(t, gc, "out", "calls")
	if len(calls.Entities) != 9 {
		t.Fatalf("calls entities = %d, want 9 (8 handlers + 1 generated, depth 1 excludes sym-far)", len(calls.Entities))
	}
	// Damping: the generated peer sorts last even though its name sorts first.
	if calls.Entities[len(calls.Entities)-1].ID != "sym-gen" {
		t.Fatalf("generated peer not last: %+v", calls.Entities)
	}
	for i := 1; i < len(calls.Entities)-1; i++ {
		if calls.Entities[i-1].Name > calls.Entities[i].Name {
			t.Fatalf("non-generated peers not name-sorted: %q before %q", calls.Entities[i-1].Name, calls.Entities[i].Name)
		}
	}
	for _, e := range calls.Entities {
		if e.Hops != 1 {
			t.Fatalf("depth-1 peer %s hops = %d, want 1", e.Name, e.Hops)
		}
		if e.ID == "sym-far" {
			t.Fatalf("depth 1 reached a second hop: %+v", e)
		}
	}
	if len(calls.Edges) != len(calls.Entities) {
		t.Fatalf("calls edges = %d, want one per entity (%d)", len(calls.Edges), len(calls.Entities))
	}

	// Determinism: the same input twice yields identical JSON bytes.
	a, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext, Target: contextTestSubject,
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(res2)
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatalf("context answer is not deterministic:\n%s\n%s", a, b)
	}
}

func TestGraphQueryContextDepth(t *testing.T) {
	core := contextFixtureCore(t)
	ctx := context.Background()

	res, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext, Target: contextTestSubject, Depth: 2,
	})
	if err != nil {
		t.Fatalf("depth 2: %v", err)
	}
	if res.Context.Depth != 2 {
		t.Fatalf("depth echo = %d, want 2", res.Context.Depth)
	}
	found := false
	for _, e := range contextGroup(t, res.Context, "out", "calls").Entities {
		if e.ID == "sym-far" {
			found = true
			if e.Hops != 2 {
				t.Fatalf("second-hop entity hops = %d, want 2", e.Hops)
			}
		}
	}
	if !found {
		t.Fatal("depth 2 missed the second hop (sym-02 -> sym-far)")
	}

	_, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext, Target: contextTestSubject, Depth: 3,
	})
	wantErr(t, nil, err, "depth must be 1..2")
}

func TestGraphQueryContextKinds(t *testing.T) {
	core := contextFixtureCore(t)
	ctx := context.Background()

	res, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext, Target: contextTestSubject, Kinds: []string{"declares"},
	})
	if err != nil {
		t.Fatalf("kinds filter: %v", err)
	}
	if len(res.Context.Groups) != 1 || res.Context.Groups[0].Kind != "declares" || res.Context.Groups[0].Direction != "in" {
		t.Fatalf("kinds=declares groups = %+v, want only the incoming declares bucket", res.Context.Groups)
	}
	// A filter excluding everything yields the subject with no groups (not an error).
	res, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext, Target: contextTestSubject, Kinds: []string{"imports"},
	})
	if err != nil {
		t.Fatalf("kinds filter excluding all: %v", err)
	}
	if len(res.Context.Groups) != 0 || res.Context.Subject == nil {
		t.Fatalf("kinds=imports groups=%+v subject=%+v", res.Context.Groups, res.Context.Subject)
	}
}

func TestGraphQueryContextBudget(t *testing.T) {
	core := contextFixtureCore(t)
	ctx := context.Background()

	// Out of range refuses — never silently clamps.
	for _, b := range []int{graphContextBudgetMin - 1, graphContextBudgetMax + 1} {
		_, err := core.GraphQuery(ctx, GraphQueryInput{
			Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext, Target: contextTestSubject, Budget: b,
		})
		wantErr(t, nil, err, "budget must be 500..20000")
	}

	// The full dossier fits at the max budget: its UsedChars IS the exact
	// canonical payload length the boundary tests pivot on.
	full, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext, Target: contextTestSubject, Budget: graphContextBudgetMax,
	})
	if err != nil {
		t.Fatalf("full context: %v", err)
	}
	if full.Context.Truncated {
		t.Fatalf("full dossier truncated at max budget (used=%d)", full.Context.UsedChars)
	}
	exact := full.Context.UsedChars
	if exact < graphContextBudgetMin {
		t.Fatalf("fixture too small for the budget boundary test: payload is %d chars, need ≥ %d", exact, graphContextBudgetMin)
	}

	// Exactly N: fits untouched, not truncated, UsedChars == N.
	atN, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext, Target: contextTestSubject, Budget: exact,
	})
	if err != nil {
		t.Fatalf("budget == N: %v", err)
	}
	if atN.Context.Truncated || atN.Context.UsedChars != exact {
		t.Fatalf("budget == payload (%d): truncated=%v used=%d", exact, atN.Context.Truncated, atN.Context.UsedChars)
	}

	// N-1: drops from the tail with the budget reason and stays inside N-1;
	// no group header is left without items.
	under, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext, Target: contextTestSubject, Budget: exact - 1,
	})
	if err != nil {
		t.Fatalf("budget == N-1: %v", err)
	}
	if !under.Context.Truncated || under.Context.TruncatedReason != graphContextReasonBudget {
		t.Fatalf("budget N-1: truncated=%v reason=%q", under.Context.Truncated, under.Context.TruncatedReason)
	}
	if under.Context.UsedChars > exact-1 {
		t.Fatalf("budget N-1: UsedChars %d exceeds the budget %d", under.Context.UsedChars, exact-1)
	}
	if contextEntityCount(under.Context) >= contextEntityCount(full.Context) {
		t.Fatal("budget N-1 dropped no items")
	}
	for _, g := range under.Context.Groups {
		if len(g.Entities) == 0 {
			t.Fatalf("an emptied group survived with its header only: %+v", g)
		}
		for _, e := range g.Edges {
			found := false
			for _, ent := range g.Entities {
				peer := e.To
				if g.Direction == "in" {
					peer = e.From
				}
				if peer == ent.ID {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("group (%s,%s) kept an edge to a dropped entity: %+v", g.Direction, g.Kind, e)
			}
		}
	}
}

func TestGraphQueryContextSubjectExceedsBudget(t *testing.T) {
	core := syntheticGraphCore(t, []model.EntityWrite{
		{ID: "sub-big", Kind: "service", Name: "huge", Description: strings.Repeat("x", 800),
			Attributes: map[string]string{"file": "services/huge/main.go"}},
		{ID: "leaf", Kind: "symbol", Name: "leaf", Attributes: map[string]string{"file": "services/huge/leaf.go"}},
	}, []model.RelationWrite{{FromID: "sub-big", ToID: "leaf", Kind: "calls"}})

	res, err := core.GraphQuery(context.Background(), GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext, Target: "sub-big", Budget: graphContextBudgetMin,
	})
	if err != nil {
		t.Fatalf("subject-overruns-budget must answer, not error: %v", err)
	}
	gc := res.Context
	if !gc.Truncated || gc.TruncatedReason != graphContextReasonSubject {
		t.Fatalf("truncated=%v reason=%q, want true/%q", gc.Truncated, gc.TruncatedReason, graphContextReasonSubject)
	}
	if gc.Subject == nil || gc.Subject.ID != "sub-big" {
		t.Fatalf("subject lost: %+v", gc.Subject)
	}
	if len(gc.Groups) != 0 {
		t.Fatalf("groups survived a subject overrun: %+v", gc.Groups)
	}
	if gc.UsedChars <= graphContextBudgetMin {
		t.Fatalf("UsedChars %d should exceed the budget %d and say so", gc.UsedChars, graphContextBudgetMin)
	}
}

func TestGraphQueryContextRefusals(t *testing.T) {
	core := contextFixtureCore(t)
	ctx := context.Background()

	_, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext,
	})
	wantErr(t, nil, err, "context needs a target")
	_, err = core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpContext, Target: "no-such-entity",
	})
	wantErr(t, nil, err, "no entity")
}
