package ops

// graph_status_test.go — Core.GraphStatus (store side + watching
// workflows + degradation) and the exact refusal strings (one wording
// per cause, each naming a next step that exists).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1 "k8s.io/api/core/v1"

	"github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

func TestGraphStatusStoreSide(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()

	res, err := core.GraphStatus(ctx, graphTestRepo)
	if err != nil {
		t.Fatalf("graph status: %v", err)
	}
	if res.Repo != graphTestRepo || res.Slug != codegraph.SlugFor(graphTestRepo) {
		t.Fatalf("repo/slug = %q/%q", res.Repo, res.Slug)
	}
	if len(res.Revisions) != 1 {
		t.Fatalf("revisions = %+v, want 1", res.Revisions)
	}
	r := res.Revisions[0]
	if r.Scope != codegraph.ScopeFor(graphTestRepo, graphTestSHA) {
		t.Fatalf("scope = %q", r.Scope)
	}
	if r.SHA12 != codegraph.ShortSHA(graphTestSHA) {
		t.Fatalf("sha12 = %q, want the folded pin %q", r.SHA12, codegraph.ShortSHA(graphTestSHA))
	}
	// The full commit the scope was built from (stamped at import).
	if r.Revision != "abc1234def0" {
		t.Fatalf("revision = %q, want the receipt's commit abc1234def0", r.Revision)
	}
	if r.Entities == 0 || r.Relations == 0 {
		t.Fatalf("counts: entities=%d relations=%d, want nonzero", r.Entities, r.Relations)
	}
	if r.IngestedRepo != graphTestRepo {
		t.Fatalf("ingestedRepo = %q, want %q", r.IngestedRepo, graphTestRepo)
	}
	if r.ImportedAt == "" || r.Age == "" {
		t.Fatalf("importedAt=%q age=%q, want both set", r.ImportedAt, r.Age)
	}
	if r.Err != "" {
		t.Fatalf("unexpected row error: %s", r.Err)
	}
	// No cluster client: the store side answers, the cluster half degrades
	// to a note.
	if len(res.Watching) != 0 {
		t.Fatalf("watching = %+v, want none without a cluster client", res.Watching)
	}
	if !strings.Contains(res.Note, "workflow state unavailable (no cluster client)") {
		t.Fatalf("note = %q, want the degraded-cluster note", res.Note)
	}

	// Determinism.
	a, _ := json.Marshal(res)
	res2, err := core.GraphStatus(ctx, graphTestRepo)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res2)
	if string(a) != string(b) {
		t.Fatalf("graph status not deterministic:\n%s\n%s", a, b)
	}
}

func TestGraphStatusUnknownRepoAndDegrades(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()

	// Unknown repo: empty revisions + a note, NOT an error.
	res, err := core.GraphStatus(ctx, "acme/unknown")
	if err != nil {
		t.Fatalf("unknown repo must answer, not error: %v", err)
	}
	if len(res.Revisions) != 0 {
		t.Fatalf("unknown repo revisions = %+v", res.Revisions)
	}
	if !strings.Contains(res.Note, "no code-graph scope is ingested") {
		t.Fatalf("unknown-repo note = %q", res.Note)
	}

	// Missing repo refuses; missing store root refuses with the shared wording.
	if _, err := core.GraphStatus(ctx, "  "); err == nil || !strings.Contains(err.Error(), "graph status needs a repo") {
		t.Fatalf("empty repo refusal = %v", err)
	}
	if _, err := NewWithClient(nil, "test", nil).GraphStatus(ctx, graphTestRepo); err == nil || !strings.Contains(err.Error(), "HARMOSTES_KNOWLEDGE_DIR") {
		t.Fatalf("no-store refusal = %v", err)
	}

	// An unreadable scope degrades per row: it names its error and the
	// readable sibling still answers.
	dir := t.TempDir()
	writeFixtureScope(t, dir)
	if err := os.WriteFile(filepath.Join(dir, codegraph.ScopeFor(graphTestRepo, "ffffffffffff")+".db"), []byte("not sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	mixed := NewWithClientAndKnowledge(nil, "test", nil, dir)
	res, err = mixed.GraphStatus(ctx, graphTestRepo)
	if err != nil {
		t.Fatalf("status over mixed scopes: %v", err)
	}
	if len(res.Revisions) != 2 {
		t.Fatalf("mixed revisions = %d, want 2 (good + unreadable row)", len(res.Revisions))
	}
	unreadable := 0
	good := 0
	for _, r := range res.Revisions {
		if r.Err != "" {
			unreadable++
		} else if r.Entities > 0 {
			good++
			// The stamped full commit (40 hex) is distinguished from the
			// sha12 scope pin — the fallback must not masquerade as it.
			if r.Revision != fixtureFullCommit || r.SHA12 != codegraph.ShortSHA(fixtureFullCommit) {
				t.Fatalf("good row revision/sha12 = %q/%q, want %q/%q", r.Revision, r.SHA12, fixtureFullCommit, codegraph.ShortSHA(fixtureFullCommit))
			}
		}
	}
	if unreadable != 1 || good != 1 {
		t.Fatalf("mixed revisions: unreadable=%d good=%d, want 1/1 (%+v)", unreadable, good, res.Revisions)
	}
}

// fixtureFullCommit is a 40-hex commit long enough to distinguish the
// stamped full revision from the 12-hex scope pin.
const fixtureFullCommit = "1234567890abcdef1234567890abcdef12345678"

// writeFixtureScope imports the vendored snapshot into dir under a
// 40-hex commit (the receipt's git.commit is rewritten in a temp copy)
// and returns that full commit — so the full-revision stamp is testable
// against the sha12 scope pin.
func writeFixtureScope(t *testing.T, dir string) string {
	t.Helper()
	srcDir := filepath.Join("..", "knowledge", "codegraph", "testdata", "snapshot")
	snapDir := t.TempDir()
	facts, err := os.ReadFile(filepath.Join(srcDir, "facts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapDir, "facts.jsonl"), facts, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(srcDir, "receipt.json"))
	if err != nil {
		t.Fatal(err)
	}
	var receipt map[string]any
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	git, _ := receipt["git"].(map[string]any)
	if git == nil {
		git = map[string]any{}
	}
	git["commit"] = fixtureFullCommit
	receipt["git"] = git
	raw, err = json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapDir, "receipt.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := codegraph.LoadSnapshotDir(snapDir)
	if err != nil {
		t.Fatalf("load fixture snapshot: %v", err)
	}
	st, err := store.Open(context.Background(), dir, codegraph.ScopeFor(graphTestRepo, fixtureFullCommit))
	if err != nil {
		t.Fatalf("open scope: %v", err)
	}
	prov := model.Provenance{
		Attempt:  "att-fixture",
		Node:     "snapshot",
		InputSHA: "fixture",
		At:       time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
	}
	if _, err := codegraph.Import(context.Background(), st, snap, prov, graphTestRepo); err != nil {
		t.Fatalf("import fixture: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return fixtureFullCommit
}

func TestGraphStatusWatchingWorkflows(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	runAt := metav1.NewTime(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	objs := []client.Object{
		&v1alpha1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name: "code-graph-harmostes", Namespace: "test",
				Annotations: map[string]string{v1alpha1.TriggerRevisionAnnotation: "manual-1"},
			},
			Spec: v1alpha1.WorkflowSpec{
				TemplateRef: "code-graph",
				Config:      json.RawMessage(`{"branch":"main","repo":"acme/widget"}`),
			},
		},
		&v1alpha1.Workflow{
			ObjectMeta: metav1.ObjectMeta{Name: "code-graph-disabled", Namespace: "test"},
			Spec: v1alpha1.WorkflowSpec{
				TemplateRef: "code-graph",
				Config:      json.RawMessage(`{"branch":"main","repo":"acme/widget"}`),
				Disabled:    true,
			},
		},
		&v1alpha1.Workflow{
			ObjectMeta: metav1.ObjectMeta{Name: "pr-review-harmostes", Namespace: "test"},
			Spec: v1alpha1.WorkflowSpec{
				TemplateRef: "pr-review",
				Config:      json.RawMessage(`{"repos":["acme/widget"],"label":"needs-review"}`),
			},
		},
		&v1alpha1.Workflow{
			// A non-code-graph template that names the repo in config.repo:
			// the TEMPLATE filter must exclude it (not only the repo filter).
			ObjectMeta: metav1.ObjectMeta{Name: "pr-review-with-repo", Namespace: "test"},
			Spec: v1alpha1.WorkflowSpec{
				TemplateRef: "pr-review",
				Config:      json.RawMessage(`{"repo":"acme/widget","label":"needs-review"}`),
			},
		},
		&v1alpha1.Workflow{
			ObjectMeta: metav1.ObjectMeta{Name: "code-graph-other", Namespace: "test"},
			Spec: v1alpha1.WorkflowSpec{
				TemplateRef: "code-graph",
				Config:      json.RawMessage(`{"branch":"main","repo":"acme/other"}`),
			},
		},
		&v1alpha1.Attempt{
			ObjectMeta: metav1.ObjectMeta{Name: "att-cg-z-new", Namespace: "test"},
			Spec: v1alpha1.AttemptSpec{
				WorkflowRef: "test/code-graph-harmostes",
				Objective:   v1alpha1.ObjectiveSpec{Kind: "code-graph", TargetedState: "abc1234def0"},
			},
			Status: v1alpha1.AttemptStatus{Phase: v1alpha1.AttemptPhaseValidated, LastRunAt: runAt},
		},
		&v1alpha1.Attempt{
			ObjectMeta: metav1.ObjectMeta{Name: "att-cg-a-old", Namespace: "test"},
			Spec: v1alpha1.AttemptSpec{
				WorkflowRef: "test/code-graph-harmostes",
				Objective:   v1alpha1.ObjectiveSpec{Kind: "code-graph", TargetedState: "000000000000"},
			},
			Status: v1alpha1.AttemptStatus{
				Phase:     v1alpha1.AttemptPhaseFailed,
				LastRunAt: metav1.NewTime(runAt.Add(-3 * time.Hour)),
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	withCluster := NewWithClientAndKnowledge(c, "test", nil, core.knowledgeDir)

	res, err := withCluster.GraphStatus(ctx, graphTestRepo)
	if err != nil {
		t.Fatalf("graph status with cluster: %v", err)
	}
	if len(res.Watching) != 2 {
		t.Fatalf("watching = %+v, want the two code-graph workflows for acme/widget", res.Watching)
	}
	if res.Watching[0].Name != "code-graph-disabled" || res.Watching[1].Name != "code-graph-harmostes" {
		t.Fatalf("watching order = %s, %s (want sorted by name)", res.Watching[0].Name, res.Watching[1].Name)
	}
	disabled := res.Watching[0]
	if !disabled.Disabled || disabled.LastAttempt != nil {
		t.Fatalf("disabled workflow = %+v, want disabled with no attempts", disabled)
	}
	live := res.Watching[1]
	if !live.TriggerPending || live.Template != "code-graph" {
		t.Fatalf("live workflow = %+v, want trigger-pending code-graph", live)
	}
	if live.LastAttempt == nil || live.LastAttempt.Name != "att-cg-z-new" ||
		live.LastAttempt.Revision != "abc1234def0" || live.LastAttempt.Phase != "validated" {
		t.Fatalf("live last attempt = %+v, want the newest attempt (att-cg-z-new @ abc1234def0 validated)", live.LastAttempt)
	}
	if strings.Contains(res.Note, "workflow state unavailable") || strings.Contains(res.Note, "no code-graph workflow watches") {
		t.Fatalf("note = %q, want neither the unavailable nor the no-watcher note", res.Note)
	}

	// No workflow watches the repo: empty watching + the honest note.
	empty := fake.NewClientBuilder().WithScheme(scheme).Build()
	noneCore := NewWithClientAndKnowledge(empty, "test", nil, core.knowledgeDir)
	res, err = noneCore.GraphStatus(ctx, graphTestRepo)
	if err != nil {
		t.Fatalf("graph status no workflows: %v", err)
	}
	if len(res.Watching) != 0 || !strings.Contains(res.Note, `no code-graph workflow watches repo "acme/widget"`) {
		t.Fatalf("no-workflow status: watching=%+v note=%q", res.Watching, res.Note)
	}

	// Attempts unavailable: workflows still list, last-attempt state
	// degrades to a note.
	failing := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*v1alpha1.AttemptList); ok {
					return errors.New("attempt api unavailable")
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
	degCore := NewWithClientAndKnowledge(failing, "test", nil, core.knowledgeDir)
	res, err = degCore.GraphStatus(ctx, graphTestRepo)
	if err != nil {
		t.Fatalf("graph status attempts unavailable: %v", err)
	}
	if len(res.Watching) != 2 {
		t.Fatalf("watching with attempts down = %+v, want both workflows", res.Watching)
	}
	for _, w := range res.Watching {
		if w.LastAttempt != nil {
			t.Fatalf("workflow %s claims a last attempt while the attempt API is down: %+v", w.Name, w.LastAttempt)
		}
	}
	if !strings.Contains(res.Note, "attempt state unavailable") {
		t.Fatalf("attempts-down note = %q", res.Note)
	}
}

// TestGraphRefusalStrings pins the exact refusal wording (one string per
// cause, each naming the next step that exists).
func TestGraphRefusalStrings(t *testing.T) {
	core := graphTestCore(t)
	ctx := context.Background()

	// No store root — exact string.
	_, err := NewWithClient(nil, "test", nil).GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: graphTestSHA})
	if err == nil || err.Error() != graphRefusalNoStore {
		t.Fatalf("no-store refusal = %q, want %q", err, graphRefusalNoStore)
	}
	if !strings.Contains(graphRefusalNoStore, "HARMOSTES_KNOWLEDGE_DIR") {
		t.Fatalf("no-store refusal lost the env name: %q", graphRefusalNoStore)
	}

	// Unpinned — exact string naming graph_status.
	t.Setenv("RIG_EXPECTED_SHA", "")
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo})
	if err == nil || err.Error() != graphRefusalUnpinned {
		t.Fatalf("unpinned refusal = %q, want %q", err, graphRefusalUnpinned)
	}
	if !strings.Contains(graphRefusalUnpinned, "graph_status") {
		t.Fatalf("unpinned refusal lacks the graph_status next step: %q", graphRefusalUnpinned)
	}

	// Unknown revision (scope exists for the repo): the refusal lists the
	// ingested revisions AND names graph_status.
	wrong := "ffffffffffff"
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: graphTestRepo, SHA: wrong})
	want := fmt.Sprintf(graphRefusalUnknownRev, graphTestRepo, codegraph.ShortSHA(wrong),
		codegraph.ScopeFor(graphTestRepo, wrong), codegraph.ShortSHA(graphTestSHA))
	if err == nil || err.Error() != want {
		t.Fatalf("unknown-revision refusal = %q, want %q", err, want)
	}
	if !strings.Contains(want, "graph_status") || !strings.Contains(want, "pin one of those") {
		t.Fatalf("unknown-revision refusal lacks next steps: %q", want)
	}

	// No scope ingested at all for the repo: the refusal names the workflow
	// and graph_status.
	otherScope := codegraph.ScopeFor("acme/none", graphTestSHA)
	_, err = core.GraphQuery(ctx, GraphQueryInput{Repo: "acme/none", SHA: graphTestSHA})
	want = fmt.Sprintf(graphRefusalNoIngest, otherScope, "acme/none", codegraph.ShortSHA(graphTestSHA), "acme/none")
	if err == nil || err.Error() != want {
		t.Fatalf("no-ingested refusal = %q, want %q", err, want)
	}
	if !strings.Contains(want, "code-graph workflow") || !strings.Contains(want, "graph_status acme/none") {
		t.Fatalf("no-ingested refusal lacks next steps: %q", want)
	}
}
