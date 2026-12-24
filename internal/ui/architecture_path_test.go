package ui

// architecture_path_test.go — the path view and the staleness chip
// (#1138): ordered steps from the ops path op, the honest no-path state,
// served-vs-latest freshness with the watching-workflow state, and the
// per-row degrade.

import (
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

const (
	archPathScope = "codegraph-acme-widget-abc1234def0"
	archPathFrom  = "module-src"
	archPathTo    = "route-/api/orders/list"
)

func archPathRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	archSeedScope(t, root, archPathScope, "acme/widget", 2)
	return root
}

func archPathURL(scope, from, to string) string {
	q := url.Values{}
	if from != "" {
		q.Set("from", from)
	}
	if to != "" {
		q.Set("to", to)
	}
	if len(q) == 0 {
		return "/architecture/" + scope + "/path"
	}
	return "/architecture/" + scope + "/path?" + q.Encode()
}

func TestArchitecturePathView(t *testing.T) {
	root := archPathRoot(t)
	ts := archServer(t, root)

	// Path exists: module-src --matched-route--> route-/api/orders/list.
	code, body := archGet(t, ts, archPathURL(archPathScope, archPathFrom, archPathTo))
	if code != 200 {
		t.Fatalf("GET path = %d body=%s", code, body[:min(len(body), 400)])
	}
	for _, want := range []string{
		`data-testid="arch-path-title"`,
		`data-testid="arch-path-form"`,
		`data-testid="arch-path-steps"`,
		`data-testid="arch-path-step"`,
		"matched-route",
		"module src",
		"src/routes/orders.js:8", // file:line pointers, not source
		"/knowledge/" + archPathScope + "/entities/",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("path view missing %q", want)
		}
	}
	// One step row for this single-edge fixture.
	if n := strings.Count(body, `data-testid="arch-path-step"`); n != 1 {
		t.Errorf("path view step rows = %d, want 1", n)
	}

	// Names resolve through the same entity resolution as the ops core.
	code, body = archGet(t, ts, archPathURL(archPathScope, "src", "/api/orders/list"))
	if code != 200 || strings.Contains(body, `data-testid="arch-path-empty"`) {
		t.Fatalf("path by name = %d, want the resolved step list", code)
	}
	if !strings.Contains(body, "matched-route") {
		t.Error("path by exact names must resolve to the same step")
	}

	// No path: the honest empty state carries the ops note naming the
	// kinds searched (reverse direction has no edge).
	code, body = archGet(t, ts, archPathURL(archPathScope, archPathTo, archPathFrom))
	if code != 200 {
		t.Fatalf("GET reverse path = %d", code)
	}
	for _, want := range []string{
		`data-testid="arch-path-empty"`,
		`data-testid="arch-path-note"`,
		"no directed path",
		"kinds searched",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("no-path view missing %q", want)
		}
	}

	// Missing params: 400 naming both ends.
	for _, u := range []string{archPathURL(archPathScope, "", ""), archPathURL(archPathScope, archPathFrom, "")} {
		code, body = archGet(t, ts, u)
		if code != 400 || !strings.Contains(body, "needs both ends") {
			t.Fatalf("GET %s = %d, want 400 naming both ends", u, code)
		}
	}

	// Unknown entity: the not-found path (404), never a rendered empty page.
	code, body = archGet(t, ts, archPathURL(archPathScope, "ghost-entity", archPathTo))
	if code != 404 || !strings.Contains(body, "no entity") {
		t.Fatalf("unknown entity = %d, want 404 no-entity; body=%s", code, body[:min(len(body), 300)])
	}

	// Unknown scope: the existing 404 gate.
	code, _ = archGet(t, ts, archPathURL("codegraph-ghost-deadbeefdead", archPathFrom, archPathTo))
	if code != 404 {
		t.Fatalf("unknown scope path = %d, want 404", code)
	}
}

func TestArchitecturePathLegacyUnstampedScope(t *testing.T) {
	root := t.TempDir()
	scope := "codegraph-legacy-repo-abc1234def0"
	st, err := store.Open(context.Background(), root, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEntity(context.Background(), model.EntityWrite{
		ID: "e1", Kind: "module", Name: "m",
		Attributes: map[string]string{"source": "wiki"}, // no ingested_repo
		Provenance: archProv("s"),
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	ts := archServer(t, root)

	code, body := archGet(t, ts, archPathURL(scope, "e1", "e1"))
	if code != 400 || !strings.Contains(body, "unstamped") {
		t.Fatalf("legacy scope path = %d, want 400 naming the missing stamp; body=%s", code, body[:min(len(body), 300)])
	}
}

// archClusterServer mounts the UI with BOTH a knowledge root and a fake
// cluster client (workflow/attempt state for the staleness chip).
func archClusterServer(t *testing.T, root string, objs ...client.Object) *httptest.Server {
	t.Helper()
	s := workflowTestServer(objs...)
	s.SetKnowledgeRoot(root)
	ts := httptest.NewServer(s.Routes())
	t.Cleanup(ts.Close)
	return ts
}

func TestArchitectureStalenessChip(t *testing.T) {
	root := t.TempDir()
	older := "codegraph-acme-widget-111111111111"
	newer := "codegraph-acme-widget-222222222222"
	archSeedScope(t, root, older, "acme/widget", 2)
	archSeedScope(t, root, newer, "acme/widget", 1)
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(root, older+".db"), base, base); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(root, newer+".db"), base.Add(2*time.Hour), base.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	// No cluster client: the chip still shows served/latest, and the
	// workflow half degrades honestly to its note.
	ts := archServer(t, root)
	code, body := archGet(t, ts, "/architecture")
	if code != 200 {
		t.Fatalf("GET /architecture = %d", code)
	}
	for _, want := range []string{
		`data-testid="arch-staleness-chip"`,
		`data-testid="arch-staleness-latest"`,
		"latest ingested",
		"111111111111",
		"222222222222",
		`data-testid="arch-staleness-stale"`, // the older revision is stale
		"workflow state unavailable (no cluster client)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("landing staleness chip missing %q", want)
		}
	}

	// The landing chip's "latest ingested" is the NEWEST revision for both
	// rows (the older row's chip is not its own revision).
	if strings.Contains(body, `data-testid="arch-staleness-latest">111111111111</code>`) {
		t.Error("landing chip must not name the older revision as latest ingested")
	}
	if n := strings.Count(body, `data-testid="arch-staleness-latest">222222222222</code>`); n != 2 {
		t.Errorf("landing chip latest-ingested occurrences = %d, want one per row (2)", n)
	}

	// Scope page of the older revision: stale + the same chip + the path
	// form entry point.
	code, body = archGet(t, ts, "/architecture/"+older)
	if code != 200 {
		t.Fatalf("GET older scope = %d", code)
	}
	for _, want := range []string{
		`data-testid="arch-staleness-chip"`,
		"served <code>111111111111</code>",
		"latest ingested <code data-testid=\"arch-staleness-latest\">222222222222</code>",
		`data-testid="arch-staleness-stale"`,
		`data-testid="arch-path-form"`,
		`data-testid="arch-path-from"`,
		`data-testid="arch-path-to"`,
		`data-testid="arch-path-submit"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("older scope page missing %q", want)
		}
	}

	// The newest revision is not stale.
	code, body = archGet(t, ts, "/architecture/"+newer)
	if code != 200 {
		t.Fatalf("GET newer scope = %d", code)
	}
	if strings.Contains(body, `data-testid="arch-staleness-stale"`) {
		t.Error("the newest ingested revision must not carry the stale marker")
	}

	// Corrupt scope: per-row degrade — arch-repo-unavailable + unreadable,
	// never a healthy-looking row.
	if err := os.WriteFile(filepath.Join(root, "codegraph-acme-bad-333333333333.db"), []byte("not sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body = archGet(t, ts, "/architecture")
	if code != 200 {
		t.Fatalf("GET /architecture with corrupt scope = %d", code)
	}
	for _, want := range []string{
		`data-testid="arch-repo-unavailable"`,
		"unreadable",
		`data-testid="arch-repo-row-codegraph-acme-bad-333333333333"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("corrupt-scope landing missing %q", want)
		}
	}
}

func TestArchitectureStalenessWorkflowStates(t *testing.T) {
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	cgWorkflow := func(name string, disabled bool, trigger string) *v1alpha1.Workflow {
		wf := &v1alpha1.Workflow{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "harmostes"},
			Spec: v1alpha1.WorkflowSpec{
				TemplateRef: "code-graph",
				Config:      []byte(`{"branch":"main","repo":"acme/widget"}`),
				Disabled:    disabled,
			},
		}
		if trigger != "" {
			wf.Annotations = map[string]string{v1alpha1.TriggerRevisionAnnotation: trigger}
		}
		return wf
	}
	seed := func(t *testing.T) string {
		root := t.TempDir()
		archSeedScope(t, root, archPathScope, "acme/widget", 2)
		return root
	}
	chip := func(t *testing.T, ts *httptest.Server) string {
		t.Helper()
		code, body := archGet(t, ts, "/architecture")
		if code != 200 {
			t.Fatalf("GET /architecture = %d", code)
		}
		return body
	}

	// pending trigger <rev>
	t.Run("pending trigger", func(t *testing.T) {
		root := seed(t)
		ts := archClusterServer(t, root, cgWorkflow("code-graph-harmostes", false, "manual-777"))
		body := chip(t, ts)
		if !strings.Contains(body, "pending trigger manual-777") {
			t.Errorf("chip must name the pending trigger: missing %q", "pending trigger manual-777")
		}
	})

	// last attempt failed
	t.Run("last attempt failed", func(t *testing.T) {
		root := seed(t)
		att := &v1alpha1.Attempt{
			ObjectMeta: metav1.ObjectMeta{Name: "att-cg-failed", Namespace: "harmostes"},
			Spec: v1alpha1.AttemptSpec{
				WorkflowRef: "harmostes/code-graph-harmostes",
				Objective:   v1alpha1.ObjectiveSpec{Kind: "code-graph", TargetedState: "abcdef123456"},
			},
			Status: v1alpha1.AttemptStatus{
				Phase:     v1alpha1.AttemptPhaseFailed,
				LastRunAt: metav1.NewTime(base),
			},
		}
		ts := archClusterServer(t, root, cgWorkflow("code-graph-harmostes", false, ""), att)
		body := chip(t, ts)
		if !strings.Contains(body, "last attempt failed (att-cg-failed @ abcdef123456)") {
			t.Errorf("chip must name the failed attempt: missing %q", "last attempt failed (att-cg-failed @ abcdef123456)")
		}
	})

	// no workflow watches this repo
	t.Run("no workflow", func(t *testing.T) {
		root := seed(t)
		ts := archClusterServer(t, root)
		body := chip(t, ts)
		if !strings.Contains(body, "no workflow watches this repo") {
			t.Errorf("chip must state the unwatched repo")
		}
	})

	// disabled watcher
	t.Run("disabled workflow", func(t *testing.T) {
		root := seed(t)
		ts := archClusterServer(t, root, cgWorkflow("code-graph-harmostes", true, ""))
		body := chip(t, ts)
		if !strings.Contains(body, "workflow code-graph-harmostes disabled") {
			t.Errorf("chip must surface the disabled watcher")
		}
	})

	// a non-code-graph workflow naming the repo is not a watcher
	t.Run("non-code-graph workflow ignored", func(t *testing.T) {
		root := seed(t)
		pr := &v1alpha1.Workflow{
			ObjectMeta: metav1.ObjectMeta{Name: "pr-review-harmostes", Namespace: "harmostes"},
			Spec: v1alpha1.WorkflowSpec{
				TemplateRef: "pr-review",
				Config:      []byte(`{"repo":"acme/widget","label":"needs-review"}`),
			},
		}
		ts := archClusterServer(t, root, pr)
		body := chip(t, ts)
		if !strings.Contains(body, "no workflow watches this repo") {
			t.Errorf("a pr-review workflow is not a graph watcher; chip = %q", "no workflow watches this repo")
		}
	})
}

func TestKnowledgeDossierPathEntryPoint(t *testing.T) {
	root := t.TempDir()
	archSeedScope(t, root, archPathScope, "acme/widget", 2)
	// a wiki scope has no graph -> no path form
	wikiScope := "wiki-harmostes"
	st, err := store.Open(context.Background(), root, wikiScope)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEntity(context.Background(), model.EntityWrite{
		ID: "e-page", Kind: "page", Name: "Home", Provenance: archProv("s"),
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	ts := archServer(t, root)

	code, body := archGet(t, ts, "/knowledge/"+archPathScope+"/entities/"+url.PathEscape(archPathFrom))
	if code != 200 {
		t.Fatalf("GET codegraph dossier = %d", code)
	}
	for _, want := range []string{
		`data-testid="arch-path-form"`,
		`action="/architecture/` + archPathScope + `/path"`,
		`name="from" value="` + archPathFrom + `"`,
		`data-testid="arch-path-to"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("codegraph dossier missing the path entry point %q", want)
		}
	}

	code, body = archGet(t, ts, "/knowledge/"+wikiScope+"/entities/e-page")
	if code != 200 {
		t.Fatalf("GET wiki dossier = %d", code)
	}
	if strings.Contains(body, `data-testid="arch-path-form"`) {
		t.Error("a wiki scope dossier must not render the code-graph path form")
	}
}
