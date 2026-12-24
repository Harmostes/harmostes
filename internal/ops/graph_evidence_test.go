package ops

// graph_evidence_test.go — edge attributes and parked unresolved edges on
// the read surface (#1135): GraphEdge.Attributes carries the evidence the
// importer recorded, overview reports the parked count, and the
// unresolved op lists the parked edges touching one entity.

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

func TestGraphQueryEdgeAttributes(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()

	// routes: the matched-route edge carries its recorded evidence.
	res, err := core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpRoutes})
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(res.Edges) != 1 {
		t.Fatalf("routes edges = %d, want 1", len(res.Edges))
	}
	attrs := res.Edges[0].Attributes
	for k, want := range map[string]string{
		"confidence": "verified",
		"method":     "GET",
		"route":      "/api/orders/list",
	} {
		if attrs[k] != want {
			t.Errorf("matched-route attribute %s = %q, want %q (attrs=%v)", k, attrs[k], want, attrs)
		}
	}

	// entity/deps edges carry attributes too (the declares edge's target name).
	res, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpEntity, Target: "2a2a91789efbf3a7e13fc413aa8ba909"})
	if err != nil {
		t.Fatalf("entity: %v", err)
	}
	if len(res.Edges) == 0 || res.Edges[0].Attributes["target"] != "src" {
		t.Fatalf("entity edges = %+v, want the declares edge with its target attribute", res.Edges)
	}

	// The fixture parks nothing: overview omits the pending count.
	res, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA, Op: GraphOpOverview})
	if err != nil {
		t.Fatalf("overview: %v", err)
	}
	if res.PendingRelationCount != 0 {
		t.Fatalf("fixture overview pendingRelationCount = %d, want 0", res.PendingRelationCount)
	}
}

func TestGraphQueryUnresolved(t *testing.T) {
	const (
		repo   = "acme/pending"
		sha    = "abc1234def0"
		local  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		peerID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, dir, codegraph.ScopeFor(repo, sha))
	if err != nil {
		t.Fatal(err)
	}
	prov := model.Provenance{Attempt: "att-pending", Node: "snapshot", InputSHA: "facts", At: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)}
	if err := st.UpsertEntity(ctx, model.EntityWrite{
		ID: local, Kind: "route", Name: "/api/local",
		Attributes: map[string]string{"ingested_repo": repo, "file": "consumer/src/local.ts", "line": "4"},
		Provenance: prov,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddPendingRelations(ctx, []model.RelationWrite{{
		FromID: local, ToID: peerID, Kind: "matched-route",
		Attributes: map[string]string{"confidence": "high", "method": "GET", "route": "/api/peer"},
		Provenance: prov,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	core := NewWithClientAndKnowledge(nil, "test", nil, dir)

	// overview reports the parked count.
	res, err := core.GraphQuery(ctx, GraphQueryInput{Repo: repo, SHA: sha, Op: GraphOpOverview})
	if err != nil {
		t.Fatalf("overview: %v", err)
	}
	if res.PendingRelationCount != 1 {
		t.Fatalf("overview pendingRelationCount = %d, want 1", res.PendingRelationCount)
	}

	// unresolved: the parked edge with its attributes; the external target
	// is not resolvable to a row (skipped), the local entity is Entity.
	res, err = core.GraphQuery(ctx, GraphQueryInput{Repo: repo, SHA: sha, Op: GraphOpUnresolved, Target: "/api/local"})
	if err != nil {
		t.Fatalf("unresolved: %v", err)
	}
	if res.Entity == nil || res.Entity.ID != local {
		t.Fatalf("unresolved entity = %+v, want the local route", res.Entity)
	}
	if len(res.Edges) != 1 {
		t.Fatalf("unresolved edges = %+v, want the one parked edge", res.Edges)
	}
	if res.Edges[0].To != peerID || res.Edges[0].Kind != "matched-route" {
		t.Fatalf("unresolved edge = %+v", res.Edges[0])
	}
	if res.Edges[0].Attributes["confidence"] != "high" || res.Edges[0].Attributes["route"] != "/api/peer" {
		t.Fatalf("unresolved edge attributes = %v, want the parked evidence", res.Edges[0].Attributes)
	}
	if len(res.Entities) != 0 {
		t.Fatalf("unresolved neighbours = %+v, want none (the target is outside the scope)", res.Entities)
	}

	// Missing target refuses like every target-addressing op.
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: repo, SHA: sha, Op: GraphOpUnresolved})
	if err == nil || !strings.Contains(err.Error(), "needs a target") {
		t.Fatalf("unresolved without target: want a target refusal, got %v", err)
	}
	// Unknown target uses the shared resolution refusal.
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: repo, SHA: sha, Op: GraphOpUnresolved, Target: "no-such-thing"})
	wantErr(t, nil, err, "op=search finds ids")
}

// TestGraphQueryUnresolvedResolvesNeighbourEntities exercises the
// transient state where both endpoints exist in the scope but the edge
// is still parked (PromotePendingRelations has not run): the unresolved
// op must resolve the peer entity in BOTH directions.
func TestGraphQueryUnresolvedResolvesNeighbourEntities(t *testing.T) {
	const (
		repo = "acme/pending-neighbours"
		sha  = "abc1234def1"
		aID  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		bID  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, dir, codegraph.ScopeFor(repo, sha))
	if err != nil {
		t.Fatal(err)
	}
	prov := model.Provenance{Attempt: "att-neighbour", Node: "snapshot", InputSHA: "facts", At: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)}
	for id, name := range map[string]string{aID: "alpha", bID: "beta"} {
		if err := st.UpsertEntity(ctx, model.EntityWrite{
			ID: id, Kind: "symbol", Name: name,
			Attributes: map[string]string{"ingested_repo": repo, "file": "src/" + name + ".go"},
			Provenance: prov,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.AddPendingRelations(ctx, []model.RelationWrite{{
		FromID: aID, ToID: bID, Kind: "calls",
		Attributes: map[string]string{"confidence": "high"},
		Provenance: prov,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	core := NewWithClientAndKnowledge(nil, "test", nil, dir)

	check := func(target, wantPeer string) {
		t.Helper()
		res, err := core.GraphQuery(ctx, GraphQueryInput{Repo: repo, SHA: sha, Op: GraphOpUnresolved, Target: target})
		if err != nil {
			t.Fatalf("unresolved %s: %v", target, err)
		}
		if len(res.Edges) != 1 {
			t.Fatalf("unresolved %s edges = %+v, want the parked edge", target, res.Edges)
		}
		if len(res.Entities) != 1 || res.Entities[0].ID != wantPeer {
			t.Fatalf("unresolved %s neighbour entities = %+v, want [%s]", target, res.Entities, wantPeer)
		}
	}
	check(aID, bID) // parked FROM the target → resolves the TO endpoint
	check(bID, aID) // target is the parked TO endpoint → resolves the FROM endpoint
}

// TestGraphQueryOverviewToleratesV1ScopeFile pins the pre-#1135 read
// path: OpenReadOnly never migrates a v1 scope file, so overview (and
// the UI census that shares PendingRelationCount) must report zero
// parked edges instead of failing on the missing table.
func TestGraphQueryOverviewToleratesV1ScopeFile(t *testing.T) {
	const (
		repo = "acme/v1scope"
		sha  = "abc1234def2"
	)
	dir := t.TempDir()
	ctx := context.Background()
	scope := codegraph.ScopeFor(repo, sha)
	st, err := store.Open(ctx, dir, scope)
	if err != nil {
		t.Fatal(err)
	}
	prov := model.Provenance{Attempt: "att-v1", Node: "snapshot", InputSHA: "facts", At: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)}
	if err := st.UpsertEntity(ctx, model.EntityWrite{
		ID: "v1-entity", Kind: "symbol", Name: "oldThing",
		Attributes: map[string]string{"ingested_repo": repo, "file": "src/old.go"},
		Provenance: prov,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+dir+"/"+scope+".db")
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DROP TABLE pending_relations`); err != nil {
		t.Fatalf("drop pending_relations: %v", err)
	}
	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 1`); err != nil {
		t.Fatalf("mark v1: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	core := NewWithClientAndKnowledge(nil, "test", nil, dir)
	res, err := core.GraphQuery(ctx, GraphQueryInput{Repo: repo, SHA: sha, Op: GraphOpOverview})
	if err != nil {
		t.Fatalf("overview over v1 scope: %v", err)
	}
	if res.PendingRelationCount != 0 {
		t.Fatalf("v1 scope pendingRelationCount = %d, want 0", res.PendingRelationCount)
	}
	if res.KindCounts["symbol"] != 1 {
		t.Fatalf("v1 scope kind counts = %v, want symbol=1", res.KindCounts)
	}
}
