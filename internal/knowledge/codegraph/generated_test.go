package codegraph

// generated_test.go — the deterministic generated/vendored path
// classification and the import-time "generated" attribute that the
// search filter, search damping (and later dead-code) share.

import (
	"context"
	"testing"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

func TestIsGeneratedPath(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"api/orders.pb.go", true},         // *.pb.go
		{"pkg/deep/types.pb.go", true},     // any depth
		{"zz_generated.deepcopy.go", true}, // zz_generated*
		{"pkg/zz_generated.conversion.go", true},
		{"schema_gen.go", true}, // *_gen.*
		{"types_gen.ts", true},
		{"vendor/x/y/z.go", true}, // dir components, any depth
		{"web/node_modules/pkg/index.js", true},
		{"third_party/foo/bar.c", true},
		{"_gen.go", false},                       // no name before _gen.
		{"internal/graph/executor.go", false},    // normal source
		{"internal/generated/helpers.go", false}, // the marker requires the documented patterns
		{"server/routes/orders.js", false},
		{"", false},
	} {
		if got := IsGeneratedPath(tc.path); got != tc.want {
			t.Errorf("IsGeneratedPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestImportStampsGeneratedAttribute(t *testing.T) {
	snap, err := LoadSnapshotDir(fixturePath(t))
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	st, err := store.Open(context.Background(), t.TempDir(), ScopeFor("acme/widget", snap.Receipt.Git.Commit))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := Import(context.Background(), st, snap, model.Provenance{Attempt: "att-gen", Node: "snapshot"}, "acme/widget"); err != nil {
		t.Fatalf("import: %v", err)
	}
	rows, err := st.Entities(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]model.Entity{}
	for _, e := range rows {
		byID[e.ID] = e
	}
	// The fixture's service entity carries props.synthetic=crossrepo →
	// stamped generated; a plain module/route carries no generated attr.
	const (
		syntheticService = "93a081dc80c2b3cc331d876d1fa3a485"
		serverRoute      = "2a2a91789efbf3a7e13fc413aa8ba909"
		serverModule     = "5a91f0d2c29a914dcf2dff3e828df834"
	)
	if got := byID[syntheticService].Attributes["generated"]; got != "true" {
		t.Errorf("synthetic service generated = %q, want %q", got, "true")
	}
	for _, id := range []string{serverRoute, serverModule} {
		if _, ok := byID[id].Attributes["generated"]; ok {
			t.Errorf("entity %s must not carry generated (got %q)", id, byID[id].Attributes["generated"])
		}
	}
}

// TestImportStampsGeneratedPath: the path list reaches import — a fact
// whose file is a generated/vendored path gets the attribute, a plain
// one does not (drives the search filter through the real import path).
func TestImportStampsGeneratedPath(t *testing.T) {
	snap, err := LoadSnapshotDir(fixturePath(t))
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	// Append one generated-path fact and one normal fact; keep the receipt
	// valid by recomputing? — no: Import verifies nothing about facts
	// hash (the loader does), we call Import directly with the loaded
	// snapshot, so mutate the in-memory snapshot only.
	for i := range snap.Facts {
		if snap.Facts[i].Name == "src" && snap.Facts[i].Repo == "server" {
			snap.Facts[i].File = "vendor/lib/index.js"
		}
	}
	st, err := store.Open(context.Background(), t.TempDir(), ScopeFor("acme/widget", snap.Receipt.Git.Commit))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := Import(context.Background(), st, snap, model.Provenance{Attempt: "att-gen", Node: "snapshot"}, "acme/widget"); err != nil {
		t.Fatalf("import: %v", err)
	}
	e, err := st.Entity(context.Background(), "5a91f0d2c29a914dcf2dff3e828df834")
	if err != nil {
		t.Fatal(err)
	}
	if got := e.Attributes["generated"]; got != "true" {
		t.Fatalf("vendored module generated = %q, want %q", got, "true")
	}
}
