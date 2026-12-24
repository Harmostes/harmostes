package ops

// graph_diff_test.go — op=diff: the revision-to-revision set
// difference (added/removed entities + edges, kind counts, ordering,
// move semantics, truncation, refusals, determinism).

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

const (
	shaDiffA = "aaaaaaaaaaaa"
	shaDiffB = "bbbbbbbbbbbb"
)

func diffTestCore(t *testing.T) *Core {
	t.Helper()
	dir := t.TempDir()
	prov := model.Provenance{
		Attempt: "att-fixture", Node: "snapshot", InputSHA: "fixture",
		At: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
	}
	write := func(sha string, ents []model.EntityWrite, rels []model.RelationWrite) {
		st, err := store.Open(context.Background(), dir, codegraph.ScopeFor(graphTestRepo, sha))
		if err != nil {
			t.Fatalf("open scope %s: %v", sha, err)
		}
		for _, e := range ents {
			if e.Attributes == nil {
				e.Attributes = map[string]string{}
			}
			e.Attributes["ingested_repo"] = graphTestRepo
			e.Provenance = prov
			if err := st.UpsertEntity(context.Background(), e); err != nil {
				t.Fatalf("upsert entity %s: %v", e.ID, err)
			}
		}
		for _, r := range rels {
			r.Provenance = prov
			if err := st.UpsertRelation(context.Background(), r); err != nil {
				t.Fatalf("upsert relation %s->%s: %v", r.FromID, r.ToID, err)
			}
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}

	write(shaDiffA, []model.EntityWrite{
		{ID: "mod-a", Kind: "module", Name: "a", Attributes: map[string]string{"file": "a.go"}},
		{ID: "sym-keep", Kind: "symbol", Name: "keep", Attributes: map[string]string{"file": "keep.go"}},
		{ID: "sym-old", Kind: "symbol", Name: "old", Attributes: map[string]string{"file": "old.go"}},
		// a "move": same name + file, new identity in B (content-hash ids)
		{ID: "sym-moved1", Kind: "symbol", Name: "moved", Attributes: map[string]string{"file": "moved.go"}},
	}, []model.RelationWrite{
		{FromID: "mod-a", ToID: "sym-keep", Kind: "declares"},
		{FromID: "sym-old", ToID: "sym-keep", Kind: "calls"},
		{FromID: "sym-moved1", ToID: "sym-keep", Kind: "calls"},
	})
	write(shaDiffB, []model.EntityWrite{
		{ID: "mod-a", Kind: "module", Name: "a", Attributes: map[string]string{"file": "a.go"}},
		{ID: "sym-keep", Kind: "symbol", Name: "keep", Attributes: map[string]string{"file": "keep.go"}},
		{ID: "sym-new", Kind: "symbol", Name: "new", Attributes: map[string]string{"file": "new.go"}},
		{ID: "sym-new2", Kind: "symbol", Name: "new2", Attributes: map[string]string{"file": "new2.go"}},
		{ID: "sym-moved2", Kind: "symbol", Name: "moved", Attributes: map[string]string{"file": "moved.go"}},
	}, []model.RelationWrite{
		{FromID: "mod-a", ToID: "sym-keep", Kind: "declares"},
		{FromID: "mod-a", ToID: "sym-new", Kind: "declares"},
		{FromID: "sym-moved2", ToID: "sym-keep", Kind: "calls"},
	})
	return NewWithClientAndKnowledge(nil, "test", nil, dir)
}

func TestGraphQueryDiff(t *testing.T) {
	core := diffTestCore(t)
	ctx := context.Background()

	res, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: shaDiffA, Op: GraphOpDiff, To: shaDiffB,
	})
	if err != nil {
		t.Fatalf("diff: %v", err)
	}
	d := res.Diff
	if d == nil {
		t.Fatal("diff payload missing")
	}
	if d.From != shaDiffA || d.To != shaDiffB {
		t.Fatalf("diff from/to = %s/%s, want %s/%s", d.From, d.To, shaDiffA, shaDiffB)
	}
	if got, want := graphEntityIDs(d.AddedEntities), []string{"sym-moved2", "sym-new", "sym-new2"}; !equalStringSlices(got, want) {
		t.Fatalf("added entities = %v, want %v (kind, name, id)", got, want)
	}
	if got, want := graphEntityIDs(d.RemovedEntities), []string{"sym-moved1", "sym-old"}; !equalStringSlices(got, want) {
		t.Fatalf("removed entities = %v, want %v", got, want)
	}
	// Move semantics: same name+file, different id -> remove + add.
	movedRemoved, movedAdded := false, false
	for _, e := range d.RemovedEntities {
		if e.ID == "sym-moved1" && e.Name == "moved" && e.File == "moved.go" {
			movedRemoved = true
		}
	}
	for _, e := range d.AddedEntities {
		if e.ID == "sym-moved2" && e.Name == "moved" && e.File == "moved.go" {
			movedAdded = true
		}
	}
	if !movedRemoved || !movedAdded {
		t.Fatalf("move must show as remove + add: added=%+v removed=%+v", d.AddedEntities, d.RemovedEntities)
	}
	// Edges (sorted by from, to, kind).
	edgeKeyOf := func(e GraphEdge) string { return e.From + "-" + e.Kind + "-" + e.To }
	var addedEdges, removedEdges []string
	for _, e := range d.AddedEdges {
		addedEdges = append(addedEdges, edgeKeyOf(e))
	}
	for _, e := range d.RemovedEdges {
		removedEdges = append(removedEdges, edgeKeyOf(e))
	}
	if got, want := addedEdges, []string{"mod-a-declares-sym-new", "sym-moved2-calls-sym-keep"}; !equalStringSlices(got, want) {
		t.Fatalf("added edges = %v, want %v", got, want)
	}
	if got, want := removedEdges, []string{"sym-moved1-calls-sym-keep", "sym-old-calls-sym-keep"}; !equalStringSlices(got, want) {
		t.Fatalf("removed edges = %v, want %v", got, want)
	}
	// Kind counts per side.
	if d.AddedCounts["symbol"] != 3 || d.RemovedCounts["symbol"] != 2 {
		t.Fatalf("counts added=%v removed=%v, want symbol 3/2", d.AddedCounts, d.RemovedCounts)
	}
	if res.Truncated {
		t.Fatal("diff truncated without a limit cut")
	}

	// Determinism: identical JSON bytes.
	a, _ := json.Marshal(res)
	res2, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: shaDiffA, Op: GraphOpDiff, To: shaDiffB,
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res2)
	if string(a) != string(b) {
		t.Fatalf("diff not deterministic:\n%s\n%s", a, b)
	}

	// Reverse direction mirrors the sets.
	rev, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: shaDiffB, Op: GraphOpDiff, To: shaDiffA,
	})
	if err != nil {
		t.Fatalf("reverse diff: %v", err)
	}
	if got, want := graphEntityIDs(rev.Diff.AddedEntities), []string{"sym-moved1", "sym-old"}; !equalStringSlices(got, want) {
		t.Fatalf("reverse added = %v, want %v", got, want)
	}
	if got, want := graphEntityIDs(rev.Diff.RemovedEntities), []string{"sym-moved2", "sym-new", "sym-new2"}; !equalStringSlices(got, want) {
		t.Fatalf("reverse removed = %v, want %v", got, want)
	}

	// Same revision: empty difference, still a diff payload.
	same, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: shaDiffA, Op: GraphOpDiff, To: shaDiffA,
	})
	if err != nil {
		t.Fatalf("same-revision diff: %v", err)
	}
	if same.Diff == nil || len(same.Diff.AddedEntities)+len(same.Diff.RemovedEntities)+len(same.Diff.AddedEdges)+len(same.Diff.RemovedEdges) != 0 {
		t.Fatalf("same-revision diff = %+v", same.Diff)
	}

	// Limit caps each list and marks truncated.
	lim, err := core.GraphQuery(ctx, GraphQueryInput{
		Repo: graphTestRepo, SHA: shaDiffA, Op: GraphOpDiff, To: shaDiffB, Limit: 1,
	})
	if err != nil {
		t.Fatalf("limit 1 diff: %v", err)
	}
	if len(lim.Diff.AddedEntities) != 1 || len(lim.Diff.RemovedEntities) != 1 ||
		len(lim.Diff.AddedEdges) != 1 || len(lim.Diff.RemovedEdges) != 1 || !lim.Truncated {
		t.Fatalf("limit 1 diff: added=%d removed=%d edgesAdd=%d edgesRem=%d truncated=%v",
			len(lim.Diff.AddedEntities), len(lim.Diff.RemovedEntities),
			len(lim.Diff.AddedEdges), len(lim.Diff.RemovedEdges), lim.Truncated)
	}
}

func TestGraphQueryDiffRefusals(t *testing.T) {
	core := diffTestCore(t)
	ctx := context.Background()

	_, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: shaDiffA, Op: GraphOpDiff})
	wantErr(t, nil, err, "diff needs a destination revision")

	// Unknown destination: refusal lists the ingested revisions.
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: shaDiffA, Op: GraphOpDiff, To: "ffffffffffff"})
	if err == nil || !strings.Contains(err.Error(), "ingested revisions") ||
		!strings.Contains(err.Error(), shaDiffA) || !strings.Contains(err.Error(), shaDiffB) {
		t.Fatalf("unknown destination refusal = %v, want the ingested list", err)
	}

	// Non-hex destination refuses via the pin floor like every pin.
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: shaDiffA, Op: GraphOpDiff, To: "zzzzzzzzzzzz"})
	wantErr(t, nil, err, "not hex")
}
