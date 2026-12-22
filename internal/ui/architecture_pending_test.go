package ui

// architecture_pending_test.go — the parked-edges census row (#1135): a
// scope that holds unresolved edges shows one extra row in the edge
// census; a scope without them shows none.

import (
	"context"
	"strings"
	"testing"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

func TestArchitecturePendingCensusRow(t *testing.T) {
	root := t.TempDir()
	scope := "codegraph-acme-pending-abc1234def0"
	st, err := store.Open(context.Background(), root, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEntity(context.Background(), model.EntityWrite{
		ID: "e-route", Kind: "route", Name: "/api/local",
		Attributes: map[string]string{"file": "consumer/src/local.ts", "line": "4", "ingested_repo": "acme/pending"},
		Provenance: archProv("s"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddPendingRelations(context.Background(), []model.RelationWrite{{
		FromID: "e-route", ToID: "peer-not-here", Kind: "matched-route",
		Attributes: map[string]string{"confidence": "high", "route": "/api/peer"},
		Provenance: archProv("s"),
	}}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	ts := archServer(t, root)

	code, body := archGet(t, ts, "/architecture/"+scope)
	if code != 200 {
		t.Fatalf("GET scope page = %d", code)
	}
	if !strings.Contains(body, `data-testid="arch-edge-census-row-unresolved"`) {
		t.Error("scope page missing the unresolved census row for a scope holding parked edges")
	}
	if !strings.Contains(body, "unresolved (parked)") {
		t.Error("unresolved census row must name what it is")
	}

	// A scope without parked edges shows no unresolved row.
	cleanScope := "codegraph-acme-clean-abc1234def0"
	archSeedScope(t, root, cleanScope, "acme/clean", 2)
	code, body = archGet(t, ts, "/architecture/"+cleanScope)
	if code != 200 {
		t.Fatalf("GET clean scope page = %d", code)
	}
	if strings.Contains(body, `data-testid="arch-edge-census-row-unresolved"`) {
		t.Error("a scope without parked edges must not render the unresolved census row")
	}
}
