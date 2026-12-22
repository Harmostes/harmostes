package ops

// graph_gc_test.go — Knowledge Scope retention (Core.GraphGC): the
// dry-run plan writes nothing, keep-N keeps the newest N by import
// time, the repo filter scopes the pass, mid-attempt revisions are
// protected, and unreadable scopes / missing keeps refuse.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1 "k8s.io/api/core/v1"

	"github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

const (
	gcRepoWidget = "acme/widget"
	gcRepoOther  = "acme/other"
)

// writeGCScope writes one tiny code-graph scope (stamped unless legacy)
// and pins its file mtime — the durable import time the GC orders by.
func writeGCScope(t *testing.T, dir, repo, sha string, mod time.Time, stamp bool) string {
	t.Helper()
	prov := model.Provenance{
		Attempt: "att-fixture", Node: "snapshot", InputSHA: "fixture",
		At: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
	}
	scope := codegraph.ScopeFor(repo, sha)
	st, err := store.Open(context.Background(), dir, scope)
	if err != nil {
		t.Fatalf("open scope %s: %v", scope, err)
	}
	attrs := map[string]string{"file": "x.go"}
	if stamp {
		attrs["ingested_repo"] = repo
	}
	if err := st.UpsertEntity(context.Background(), model.EntityWrite{
		ID: "e-" + sha, Kind: "symbol", Name: "entity", Attributes: attrs, Provenance: prov,
	}); err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, scope+".db")
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
	return scope
}

// gcFixtureDir lays out: acme/widget with 4 ingested revisions (s1
// oldest .. s4 newest), acme/other with 2, an unstamped legacy widget
// scope? — no: an unrelated wiki-named db that GC must ignore.
func gcFixtureDir(t *testing.T) (dir string, ids map[string]string) {
	t.Helper()
	dir = t.TempDir()
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	shas := map[string]string{
		"w1": "111111111111", "w2": "222222222222", "w3": "333333333333", "w4": "444444444444",
		"o1": "aaaaaaa11111", "o2": "bbbbbbb22222",
	}
	ids = map[string]string{}
	ids["w1"] = writeGCScope(t, dir, gcRepoWidget, shas["w1"], base.Add(1*time.Hour), true)
	ids["w2"] = writeGCScope(t, dir, gcRepoWidget, shas["w2"], base.Add(2*time.Hour), true)
	ids["w3"] = writeGCScope(t, dir, gcRepoWidget, shas["w3"], base.Add(3*time.Hour), true)
	ids["w4"] = writeGCScope(t, dir, gcRepoWidget, shas["w4"], base.Add(4*time.Hour), true)
	ids["o1"] = writeGCScope(t, dir, gcRepoOther, shas["o1"], base.Add(5*time.Hour), true)
	ids["o2"] = writeGCScope(t, dir, gcRepoOther, shas["o2"], base.Add(6*time.Hour), true)
	// a non-codegraph scope the GC must never consider
	if err := os.WriteFile(filepath.Join(dir, "wiki-acme-widget.db"), []byte("not a code graph"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, ids
}

func gcCore(dir string) *Core {
	return NewWithClientAndKnowledge(nil, "test", nil, dir)
}

func gcScopeRows(res *GraphGCResult) map[string]GraphGCScope {
	out := map[string]GraphGCScope{}
	for _, s := range res.Scopes {
		out[s.Scope] = s
	}
	return out
}

func TestGraphGCDryRunPlan(t *testing.T) {
	dir, ids := gcFixtureDir(t)
	core := gcCore(dir)
	ctx := context.Background()

	res, err := core.GraphGC(ctx, GraphGCInput{Keep: 2, DryRun: true})
	if err != nil {
		t.Fatalf("gc dry-run: %v", err)
	}
	if !res.DryRun || res.Keep != 2 {
		t.Fatalf("result echo: dryRun=%v keep=%d", res.DryRun, res.Keep)
	}
	rows := gcScopeRows(res)
	// widget: newest 2 kept (w4, w3), oldest 2 designated for removal.
	for _, kept := range []string{"w4", "w3"} {
		if r := rows[ids[kept]]; !r.Kept || r.Removed {
			t.Fatalf("widget %s = %+v, want kept", kept, r)
		}
	}
	for _, gone := range []string{"w2", "w1"} {
		if r := rows[ids[gone]]; r.Kept || !r.Removed {
			t.Fatalf("widget %s = %+v, want designated for removal", gone, r)
		}
	}
	// other: 2 scopes, keep 2 -> both kept (a single-scope repo is never
	// dropped either).
	for _, kept := range []string{"o2", "o1"} {
		if r := rows[ids[kept]]; !r.Kept || r.Removed {
			t.Fatalf("other %s = %+v, want kept", kept, r)
		}
	}
	if res.Removed != 2 {
		t.Fatalf("planned removals = %d, want 2", res.Removed)
	}
	if len(res.Scopes) != 6 {
		t.Fatalf("scopes = %d, want 6 code-graph scopes (the wiki scope is never considered)", len(res.Scopes))
	}
	// Deterministic order: repo asc, newest import first.
	wantOrder := []string{ids["o2"], ids["o1"], ids["w4"], ids["w3"], ids["w2"], ids["w1"]}
	var gotOrder []string
	for _, s := range res.Scopes {
		gotOrder = append(gotOrder, s.Scope)
	}
	if !equalStringSlices(gotOrder, wantOrder) {
		t.Fatalf("result order = %v, want %v", gotOrder, wantOrder)
	}
	// Dry run writes nothing: every file (and the wiki db) still exists.
	for name, scope := range ids {
		if _, err := os.Stat(filepath.Join(dir, scope+".db")); err != nil {
			t.Fatalf("dry-run removed %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "wiki-acme-widget.db")); err != nil {
		t.Fatalf("dry-run touched the wiki scope: %v", err)
	}
	if res.ReclaimedBytes == 0 {
		t.Fatal("dry-run should report the bytes the plan frees")
	}

	// Determinism: identical JSON bytes on repeat.
	a, _ := json.Marshal(res)
	res2, err := core.GraphGC(ctx, GraphGCInput{Keep: 2, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res2)
	if string(a) != string(b) {
		t.Fatalf("gc plan not deterministic:\n%s\n%s", a, b)
	}
}

func TestGraphGCExecute(t *testing.T) {
	dir, ids := gcFixtureDir(t)
	core := gcCore(dir)
	ctx := context.Background()

	res, err := core.GraphGC(ctx, GraphGCInput{Keep: 2})
	if err != nil {
		t.Fatalf("gc keep 2: %v", err)
	}
	if res.DryRun || res.Removed != 2 {
		t.Fatalf("result: dryRun=%v removed=%d, want live with 2 removed", res.DryRun, res.Removed)
	}
	// The two oldest widget scopes are gone; everything kept remains.
	for _, gone := range []string{"w1", "w2"} {
		if _, err := os.Stat(filepath.Join(dir, ids[gone]+".db")); !os.IsNotExist(err) {
			t.Fatalf("widget %s still exists (err=%v)", gone, err)
		}
	}
	for _, kept := range []string{"w3", "w4", "o1", "o2"} {
		if _, err := os.Stat(filepath.Join(dir, ids[kept]+".db")); err != nil {
			t.Fatalf("kept scope %s missing: %v", kept, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "wiki-acme-widget.db")); err != nil {
		t.Fatalf("gc touched the wiki scope: %v", err)
	}

	// A second pass with keep 1 keeps only the newest widget scope.
	res, err = core.GraphGC(ctx, GraphGCInput{Keep: 1, Repo: gcRepoWidget})
	if err != nil {
		t.Fatalf("gc keep 1 widget: %v", err)
	}
	if res.Removed != 1 {
		t.Fatalf("keep 1 pass removed=%d, want 1 (w3, leaving w4)", res.Removed)
	}
	if _, err := os.Stat(filepath.Join(dir, ids["w3"]+".db")); !os.IsNotExist(err) {
		t.Fatalf("w3 should be gone after keep 1: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ids["w4"]+".db")); err != nil {
		t.Fatalf("w4 (newest) must survive keep 1: %v", err)
	}
	// The other repo was filtered out and keeps both of its scopes.
	for _, kept := range []string{"o1", "o2"} {
		if _, err := os.Stat(filepath.Join(dir, ids[kept]+".db")); err != nil {
			t.Fatalf("filtered-out repo scope %s missing: %v", kept, err)
		}
	}
}

func TestGraphGCRepoFilterSlug(t *testing.T) {
	dir, ids := gcFixtureDir(t)
	core := gcCore(dir)
	ctx := context.Background()

	// The slug fold matches too (the repo filter accepts identity, slug,
	// or fold).
	slug := codegraph.SlugFor(gcRepoOther)
	res, err := core.GraphGC(ctx, GraphGCInput{Keep: 1, Repo: slug, DryRun: true})
	if err != nil {
		t.Fatalf("gc by slug: %v", err)
	}
	if len(res.Scopes) != 2 {
		t.Fatalf("slug-filtered scopes = %d, want the two acme/other scopes", len(res.Scopes))
	}
	rows := gcScopeRows(res)
	if r := rows[ids["o1"]]; r.Kept || !r.Removed {
		t.Fatalf("o1 = %+v, want removed (older of the two)", r)
	}
	if r := rows[ids["o2"]]; !r.Kept || r.Removed {
		t.Fatalf("o2 = %+v, want kept (newest)", r)
	}
}

func TestGraphGCRefusals(t *testing.T) {
	dir, _ := gcFixtureDir(t)
	core := gcCore(dir)
	ctx := context.Background()

	for _, keep := range []int{0, -3} {
		_, err := core.GraphGC(ctx, GraphGCInput{Keep: keep})
		wantErr(t, nil, err, "keep must be >= 1")
	}
	_, err := core.GraphGC(ctx, GraphGCInput{Keep: graphGCKeepMax + 1})
	wantErr(t, nil, err, "safe ceiling")

	// No store root refuses loudly.
	_, err = NewWithClient(nil, "test", nil).GraphGC(ctx, GraphGCInput{Keep: 1})
	wantErr(t, nil, err, "HARMOSTES_KNOWLEDGE_DIR")

	// An unreadable code-graph scope refuses the whole plan (never act
	// blind next to a scope we cannot read).
	bad := filepath.Join(dir, "codegraph-acme-bad-dddddddddddd.db")
	if err := os.WriteFile(bad, []byte("this is not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = core.GraphGC(ctx, GraphGCInput{Keep: 2, DryRun: true})
	if err == nil || (!strings.Contains(err.Error(), "refusing to plan GC") && !strings.Contains(err.Error(), "cannot be opened")) {
		t.Fatalf("unreadable scope refusal = %v", err)
	}
}

func TestGraphGCProtectsMidAttemptRevision(t *testing.T) {
	dir, ids := gcFixtureDir(t)
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	att := &v1alpha1.Attempt{
		ObjectMeta: metav1.ObjectMeta{Name: "att-cg-live", Namespace: "test"},
		Spec: v1alpha1.AttemptSpec{
			WorkflowRef: "test/wf-code-graph",
			Objective:   v1alpha1.ObjectiveSpec{Kind: "code-graph", TargetedState: "333333333333"},
		},
		Status: v1alpha1.AttemptStatus{Phase: v1alpha1.AttemptPhaseReconciling},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(att).Build()
	core := NewWithClientAndKnowledge(c, "test", nil, dir)

	res, err := core.GraphGC(context.Background(), GraphGCInput{Keep: 1, DryRun: true})
	if err != nil {
		t.Fatalf("gc with active attempt: %v", err)
	}
	rows := gcScopeRows(res)
	// w4 is the newest (kept by rank); w3 is OLDER than keep=1 but its
	// revision has an active attempt -> protected and kept.
	if r := rows[ids["w4"]]; !r.Kept || r.Removed || r.Protected {
		t.Fatalf("w4 = %+v, want kept by rank (not protected)", r)
	}
	if r := rows[ids["w3"]]; !r.Kept || r.Removed || !r.Protected {
		t.Fatalf("w3 = %+v, want kept + protected (mid-attempt revision)", r)
	}
	// w2/w1 still designated for removal.
	for _, gone := range []string{"w2", "w1"} {
		if r := rows[ids[gone]]; !r.Removed {
			t.Fatalf("%s = %+v, want removed", gone, r)
		}
	}
}
