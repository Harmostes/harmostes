package codegraph

// pending_test.go — wire edge evidence and the parked-edge contract
// (#1135): relation extras pass through as attributes, out-of-snapshot
// edges are parked (unresolved) instead of dropped, and a later import
// that brings the target promotes them.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

func TestRelationUnmarshalKeepsWireExtras(t *testing.T) {
	var r Relation
	if err := json.Unmarshal([]byte(`{"kind":"calls","target":"fmt.Println","target_origin":"stdlib","confidence":"verified"}`), &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if r.Kind != "calls" || r.Target != "fmt.Println" || r.TargetID != "" {
		t.Fatalf("documented fields = %+v", r)
	}
	if r.Props["target_origin"] != "stdlib" || r.Props["confidence"] != "verified" {
		t.Fatalf("wire extras not kept: %v", r.Props)
	}
	if _, ok := r.Props["kind"]; ok {
		t.Fatal("documented fields must not leak into Props")
	}
}

func TestImportParksOutOfSnapshotEdgesAndPromotes(t *testing.T) {
	snap, err := LoadSnapshotDir(fixturePath(t))
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	// Add one fact whose relation points at an entity OUTSIDE the snapshot
	// (a cluster peer), carrying a wire extra on the relation.
	snap.Facts = append(snap.Facts, Fact{
		Kind: "route", Name: "/api/peer", File: "consumer/src/peer.ts", Repo: "consumer",
		ID:    "peerclient000000000000000000000001",
		Props: map[string]any{"method": "GET"},
		Relations: []Relation{
			{Kind: "calls", Target: "peer.route", TargetID: "peerroute000000000000000000000001", Props: map[string]any{"confidence": "verified"}},
		},
	})
	st, err := store.Open(context.Background(), t.TempDir(), ScopeFor("acme/widget", snap.Receipt.Git.Commit))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	prov := model.Provenance{Attempt: "att-park", Node: "snapshot"}
	stats, err := Import(context.Background(), st, snap, prov, "acme/widget")
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if stats.SkippedOutOfSnapshot != 1 {
		t.Fatalf("SkippedOutOfSnapshot = %d, want 1 (the peer edge)", stats.SkippedOutOfSnapshot)
	}
	if stats.Promoted != 0 {
		t.Fatalf("Promoted = %d, want 0 (the peer is absent)", stats.Promoted)
	}
	rows, err := st.PendingRelations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("pending relations = %v, want the parked peer edge (not dropped)", rows)
	}
	if rows[0].FromID != "peerclient000000000000000000000001" || rows[0].ToID != "peerroute000000000000000000000001" || rows[0].Kind != "calls" {
		t.Fatalf("parked edge = %+v", rows[0])
	}
	if rows[0].Attributes["target"] != "peer.route" || rows[0].Attributes["confidence"] != "verified" {
		t.Fatalf("parked attributes = %v, want target name + wire extra", rows[0].Attributes)
	}

	// The peer arrives in a later import into the same scope: the parked
	// edge promotes to a real relation.
	if err := st.UpsertEntity(context.Background(), model.EntityWrite{
		ID: "peerroute000000000000000000000001", Kind: "route", Name: "peer.route",
		Attributes: map[string]string{"ingested_repo": "acme/widget"},
		Provenance: model.Provenance{Attempt: "att-park", Node: "snapshot", InputSHA: "facts", At: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)},
	}); err != nil {
		t.Fatal(err)
	}
	promoted, err := st.PromotePendingRelations(context.Background())
	if err != nil || promoted != 1 {
		t.Fatalf("promote = %d err=%v, want 1", promoted, err)
	}
	rels, err := st.RelationsFrom(context.Background(), "peerclient000000000000000000000001")
	if err != nil || len(rels) != 1 {
		t.Fatalf("relations from client = %v err=%v, want the promoted edge", rels, err)
	}
	if rels[0].Kind != "calls" || rels[0].ToID != "peerroute000000000000000000000001" || rels[0].Attributes["confidence"] != "verified" {
		t.Fatalf("promoted relation = %+v, want edge + wire extra kept", rels[0])
	}
	if n, err := st.PendingRelationCount(context.Background()); err != nil || n != 0 {
		t.Fatalf("pending after promotion = %d err=%v, want 0", n, err)
	}
}

func TestImportFlattensRelationWireExtras(t *testing.T) {
	// The fixture's server module imports fmt (a stdlib relation with
	// target_origin) — the importer must flatten that extra into the
	// relation's attributes so the read surface can show it.
	snap, err := LoadSnapshotDir(fixturePath(t))
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	st, err := store.Open(context.Background(), t.TempDir(), ScopeFor("acme/widget", snap.Receipt.Git.Commit))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := Import(context.Background(), st, snap, model.Provenance{Attempt: "att-extras", Node: "snapshot"}, "acme/widget"); err != nil {
		t.Fatalf("import: %v", err)
	}
	rels, err := st.RelationsByKind(context.Background(), "matched-route", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 1 {
		t.Fatalf("matched-route relations = %d, want 1", len(rels))
	}
	// The matched-route edge carries its recorded evidence.
	for k, want := range map[string]string{"confidence": "verified", "method": "GET", "route": "/api/orders/list"} {
		if got := rels[0].Attributes[k]; got != want {
			t.Errorf("matched-route attribute %s = %q, want %q", k, got, want)
		}
	}
}
