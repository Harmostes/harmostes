package store

// pending_test.go — parked unresolved edges (#1135): a target outside the
// scope no longer drops the edge; promotion lands it once both endpoints
// exist; the census and the scope-delete path stay consistent.

import (
	"context"
	"testing"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
)

func TestPendingRelationsParkAndPromote(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()
	mustUpsertEntity(t, s, "local-a", "symbol", "localA", "", testProv)

	// Park an edge whose target is outside the scope.
	parked := model.RelationWrite{
		FromID: "local-a", ToID: "peer-b", Kind: "matched-route",
		Attributes: map[string]string{"confidence": "high", "target": "/api/orders"},
		Provenance: testProv,
	}
	if err := s.AddPendingRelations(ctx, []model.RelationWrite{parked}); err != nil {
		t.Fatalf("park: %v", err)
	}
	// Re-parking is an idempotent upsert (same row, refreshed attributes).
	if err := s.AddPendingRelations(ctx, []model.RelationWrite{parked}); err != nil {
		t.Fatalf("re-park: %v", err)
	}
	if n, err := s.PendingRelationCount(ctx); err != nil || n != 1 {
		t.Fatalf("pending count = %d err=%v, want 1", n, err)
	}
	rows, err := s.PendingRelations(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pending relations = %v err=%v", rows, err)
	}
	if rows[0].Attributes["confidence"] != "high" || rows[0].Attributes["target"] != "/api/orders" {
		t.Fatalf("parked attributes = %v, want confidence+target kept", rows[0].Attributes)
	}
	// Both directions of PendingRelationsFor resolve the parked row.
	for _, id := range []string{"local-a", "peer-b"} {
		got, err := s.PendingRelationsFor(ctx, id)
		if err != nil || len(got) != 1 {
			t.Fatalf("pending for %s = %v err=%v, want the parked row", id, got, err)
		}
	}
	// The edge is NOT a relation yet.
	rels, err := s.RelationsFrom(ctx, "local-a")
	if err != nil || len(rels) != 0 {
		t.Fatalf("relations from local-a = %v err=%v, want none before promotion", rels, err)
	}
	// Promotion without the target is a no-op.
	if n, err := s.PromotePendingRelations(ctx); err != nil || n != 0 {
		t.Fatalf("promote without target = %d err=%v, want 0", n, err)
	}

	// The target arrives (a later import into the same scope).
	mustUpsertEntity(t, s, "peer-b", "route", "/api/orders", "", testProv)
	n, err := s.PromotePendingRelations(ctx)
	if err != nil || n != 1 {
		t.Fatalf("promote = %d err=%v, want 1", n, err)
	}
	rels, err = s.RelationsFrom(ctx, "local-a")
	if err != nil || len(rels) != 1 {
		t.Fatalf("relations from local-a = %v err=%v, want the promoted edge", rels, err)
	}
	if rels[0].ToID != "peer-b" || rels[0].Kind != "matched-route" || rels[0].Attributes["confidence"] != "high" {
		t.Fatalf("promoted relation = %+v, want the parked edge verbatim", rels[0])
	}
	if rels[0].Provenance != testProv {
		t.Fatalf("promoted provenance = %+v, want the parked provenance %+v (evidence-chain invariant)", rels[0].Provenance, testProv)
	}
	if n, err := s.PendingRelationCount(ctx); err != nil || n != 0 {
		t.Fatalf("pending after promotion = %d err=%v, want 0", n, err)
	}
	// Promotion does not log twice / is a no-op on the second call.
	if n, err := s.PromotePendingRelations(ctx); err != nil || n != 0 {
		t.Fatalf("second promote = %d err=%v, want 0", n, err)
	}
}

// #1156 (review carry): PromotePendingRelations must select the candidate
// edges INSIDE its BEGIN IMMEDIATE write transaction. A read-outside-tx
// select can see endpoints that a concurrent writer deletes before the
// promotion transaction starts — the stale todo then inserts a relation
// whose target is gone (FK failure). With the select inside the tx, the
// promotion either sees the current snapshot or waits for the writer.
func TestPromotePendingRelationsSelectionInsideWriteTx(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s0, err := Open(ctx, dir, "wiki-harmostes")
	if err != nil {
		t.Fatalf("open s0: %v", err)
	}
	defer func() { _ = s0.Close() }()
	s1, err := Open(ctx, dir, "wiki-harmostes")
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	defer func() { _ = s1.Close() }()
	mustUpsertEntity(t, s0, "local-a", "symbol", "localA", "", testProv)
	mustUpsertEntity(t, s0, "peer-b", "route", "/api/orders", "", testProv)
	if err := s0.AddPendingRelations(ctx, []model.RelationWrite{{
		FromID: "local-a", ToID: "peer-b", Kind: "matched-route", Provenance: testProv,
	}}); err != nil {
		t.Fatalf("park: %v", err)
	}

	// Hold an uncommitted delete of the target (and its parked row) on s0.
	// A promoter selecting outside its tx reads the pre-delete snapshot, then
	// waits for s0's lock and applies a stale todo after the commit.
	tx, err := s0.beginWrite(ctx, "erase target")
	if err != nil {
		t.Fatalf("begin erase tx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pending_relations WHERE from_id = 'local-a' AND to_id = 'peer-b'`); err != nil {
		_ = tx.Rollback()
		t.Fatalf("erase parked row: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM entities WHERE id = 'peer-b'`); err != nil {
		_ = tx.Rollback()
		t.Fatalf("erase target entity: %v", err)
	}

	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := s1.PromotePendingRelations(ctx)
		done <- result{n, err}
	}()
	time.Sleep(300 * time.Millisecond) // let the promoter reach the write lock
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit erase tx: %v", err)
	}
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("promotion raced the target deletion: %v", res.err)
		}
		if res.n != 0 {
			t.Fatalf("promoted = %d after concurrent target deletion, want 0", res.n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("promotion did not finish after the erase transaction committed")
	}
	if rels, err := s1.RelationsFrom(ctx, "local-a"); err != nil || len(rels) != 0 {
		t.Fatalf("relations from local-a = %v err=%v, want none", rels, err)
	}
}

func TestPendingRelationsCleanedByDeleteEntity(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()
	mustUpsertEntity(t, s, "local-a", "symbol", "localA", "", testProv)
	mustUpsertEntity(t, s, "local-b", "symbol", "localB", "", testProv)
	if err := s.AddPendingRelations(ctx, []model.RelationWrite{
		{FromID: "local-a", ToID: "ghost", Kind: "calls", Provenance: testProv},
		{FromID: "local-b", ToID: "local-a", Kind: "calls", Provenance: testProv},
	}); err != nil {
		t.Fatalf("park: %v", err)
	}
	if err := s.DeleteEntity(ctx, "local-a", testProv); err != nil {
		t.Fatalf("delete entity with pending edges: %v", err)
	}
	rows, err := s.PendingRelations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Both rows touched local-a (as source and as target): both are gone —
	// a dangling pending row is corrupt audit data, not evidence.
	if len(rows) != 0 {
		t.Fatalf("pending after delete = %v, want none", rows)
	}
}

func TestPendingRelationsRequireProvenance(t *testing.T) {
	s := openTestScope(t)
	ctx := context.Background()
	bad := model.Provenance{}
	if err := s.AddPendingRelations(ctx, []model.RelationWrite{{FromID: "a", ToID: "b", Kind: "calls", Provenance: bad}}); err == nil {
		t.Fatal("parking without provenance must refuse (the evidence-chain contract)")
	}
	if err := s.AddPendingRelations(ctx, []model.RelationWrite{{FromID: "", ToID: "b", Kind: "calls", Provenance: testProv}}); err == nil {
		t.Fatal("parking without fromID must refuse")
	}
}

// TestReadSurfaceToleratesV1ScopeFile pins the pre-#1135 shape: a v1
// scope file has no pending_relations table and OpenReadOnly never
// migrates it. Every pending read must answer zero/empty, not fail.
func TestReadSurfaceToleratesV1ScopeFile(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	const scope = "codegraph-acme-v1-abc1234def0"
	w, err := Open(ctx, dir, scope)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	mustUpsertEntity(t, w, "v1-entity", "symbol", "oldThing", "", testProv)
	if _, err := w.db.ExecContext(ctx, `DROP TABLE pending_relations`); err != nil {
		t.Fatalf("drop pending_relations: %v", err)
	}
	if _, err := w.db.ExecContext(ctx, `PRAGMA user_version = 1`); err != nil {
		t.Fatalf("mark v1: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	ro, err := OpenReadOnly(ctx, dir, scope)
	if err != nil {
		t.Fatalf("OpenReadOnly v1 scope: %v", err)
	}
	defer func() { _ = ro.Close() }()
	if n, err := ro.PendingRelationCount(ctx); err != nil || n != 0 {
		t.Fatalf("v1 pending count = %d err=%v, want 0, nil", n, err)
	}
	if rows, err := ro.PendingRelations(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("v1 pending relations = %v err=%v, want empty, nil", rows, err)
	}
	if rows, err := ro.PendingRelationsFor(ctx, "v1-entity"); err != nil || len(rows) != 0 {
		t.Fatalf("v1 pending relations for = %v err=%v, want empty, nil", rows, err)
	}
}
