// Component tier for the new-template authoring page (#1087 slice 5b):
// the page's DOM contract, pinned exactly as the Playwright layer will drive
// it. Package ui (not ui_test — ui_test cannot reach the unexported
// handler, and the production route line in server.go is the parent
// integration's): the handler mounts on a test-local mux behind the REAL
// auth middleware, so the tests are green before and after the route lands.
// The island here is EDITABLE — the one structural difference from the
// detail page's read-only mount — and the palette's plugin vocabulary
// degrades honestly: no reachable source means free-text inputs, never an
// error page.
package ui

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakectrl "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/k8s"
)

// newTemplateNewServer builds a minimal Server for the authoring page: no
// CRs are needed (the page reads and writes none), only the write gate and —
// for the vocabulary leg — a reachable template source (ts, nil = unset).
func newTemplateNewServer(t *testing.T, ts *TemplateSource) http.Handler {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	fake := fakectrl.NewClientBuilder().WithScheme(k8s.Scheme()).Build()
	srv, err := New(fake, "harmostes", logger, nil, nil)
	if err != nil {
		t.Fatalf("server: %v", err)
	}
	// Fixture/dev servers exist to exercise the write path (the production
	// binary never enables dev writes).
	srv.SetDevWriteEnabled(true)
	if ts != nil {
		srv.SetTemplateSource(ts)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /templates/new", srv.handleTemplateNew)
	return srv.authMiddleware(mux)
}

func getTemplateNewPage(t *testing.T, h http.Handler, headers map[string]string) *goquery.Document {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "/templates/new", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /templates/new: status %d\n%s", rec.Code, rec.Body.String())
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rec.Body.String()))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return doc
}

func testID(t *testing.T, doc *goquery.Document, id string) *goquery.Selection {
	t.Helper()
	sel := doc.Find(`[data-testid="` + id + `"]`)
	if sel.Length() == 0 {
		t.Errorf("no [data-testid=%s] elements found", id)
	}
	return sel
}

// templateNewTestIDs — every hook the page ships (DESIGN.md registry).
var templateNewTestIDs = []string{
	"new-name", "new-name-status", "new-description",
	"canvas-island-new", "view-toggle-code", "view-toggle-canvas",
	"palette", // palette-vocabulary renders only WITH a source — asserted per-case below
	"palette-prepare-plugin", "palette-agent-plugin", "palette-deploy-plugin",
	"agent-toggle",
	"inspector-new", "inspector-new-empty", "inspector-new-node", "inspector-apply",
	"test-loop", "test-run", "test-status", "test-link", "test-error",
	"create-panel", "create-button", "create-status",
}

func TestComponent_TemplateNew_RendersEditableSkeletonPage(t *testing.T) {
	doc := getTemplateNewPage(t, newTemplateNewServer(t, nil), map[string]string{
		"X-Harmostes-Dev-User": "writer",
	})

	// The skeleton document rides in the code-island source template, the
	// same mount seam the detail page uses.
	src := doc.Find("#code-island-source")
	if src.Length() != 1 {
		t.Fatalf("code-island-source template elements = %d, want 1", src.Length())
	}
	if text := src.Text(); !strings.Contains(text, "kind: WorkflowTemplate") {
		t.Errorf("skeleton document does not declare a WorkflowTemplate — got %.120q", text)
	}

	// THE authoring difference: no data-readonly on the code island. A
	// read-only mount here would make the whole page theater.
	island := testID(t, doc, "code-island")
	if _, has := island.Attr("data-readonly"); has {
		t.Error("code island carries data-readonly — the authoring page must mount it EDITABLE")
	}

	for _, id := range templateNewTestIDs {
		testID(t, doc, id)
	}

	// The glue script is page-local; the page must reference it (the test
	// loop's glue is the shared template-test-glue.js — also on the detail
	// page for cluster-native templates).
	if doc.Find(`script[src*="new-template-glue.js"]`).Length() != 1 {
		t.Error("new-template-glue.js not referenced — the page's behavior is missing")
	}
	if doc.Find(`script[src*="template-test-glue.js"]`).Length() != 1 {
		t.Error("template-test-glue.js not referenced — the shared test loop glue is missing")
	}

	// The 5b propose-new creation shortcut is RETIRED (#1112): new templates
	// always start cluster-native — Save creates the CR. The save panel
	// renders regardless of a template source (saving needs none); with no
	// source the panel says export needs a document-mode source, and the
	// vocabulary element is absent — its absence IS the "no vocabulary"
	// state, the pickers render as free-text inputs.
	for _, retired := range []string{"propose-new-button", "propose-new", "propose-new-status", "propose-new-link", "propose-new-source"} {
		if n := doc.Find(`[data-testid="` + retired + `"]`).Length(); n != 0 {
			t.Errorf("retired propose-new hook %q rendered — the creation shortcut must stay retired (#1112)", retired)
		}
	}
	if n := doc.Find(`[data-testid="create-panel"]`).Length(); n != 1 {
		t.Error("save panel missing with no template source configured — Save only needs the cluster")
	}
	if txt := testID(t, doc, "create-panel").Text(); strings.Contains(txt, "Export to the template repository github:") {
		t.Error("no source configured, yet the save panel names an export target")
	}
	if doc.Find(`input[type="text"][data-testid="palette-prepare-plugin"]`).Length() != 1 {
		t.Error("palette prepare picker is not a free-text input — the degraded form must be an input")
	}
	if n := doc.Find(`[data-testid="palette-vocabulary"]`).Length(); n != 0 {
		t.Errorf("palette-vocabulary elements = %d, want 0 (no source configured)", n)
	}
}

// TestComponent_TemplateNew_VocabularyEmbedded upgrades the contract: with a
// REACHABLE template source (a fake forge over the APIBase override), the
// page embeds the plugins/ vocabulary — the glue's select upgrade has real
// data to work with. The propose panel renders too (a source exists to
// propose against).
func TestComponent_TemplateNew_VocabularyEmbedded(t *testing.T) {
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/contents/plugins") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"name":"pr-review.py","path":"plugins/pr-review.py","type":"file"},
			{"name":"wiki-fetch.py","path":"plugins/wiki-fetch.py","type":"file"}
		]`))
	}))
	t.Cleanup(forge.Close)

	ts := &TemplateSource{
		Host: "github", Owner: "golden-owner", Repo: "golden-repo",
		BaseBranch: "main", Path: "template.yaml",
		APIBase: forge.URL,
	}
	doc := getTemplateNewPage(t, newTemplateNewServer(t, ts), map[string]string{
		"X-Harmostes-Dev-User": "writer",
	})

	vocab := testID(t, doc, "palette-vocabulary")
	if vocab.Length() != 1 {
		t.Fatalf("palette-vocabulary elements = %d, want 1 (a source is configured)", vocab.Length())
	}
	// Verbatim JSON — parseable as an ARRAY (the glue's JSON.parse contract;
	// a JS-escaped string literal would parse as a string instead).
	txt := strings.TrimSpace(vocab.Text())
	if !strings.HasPrefix(txt, "[") || !strings.HasSuffix(txt, "]") {
		t.Errorf("embedded vocabulary = %q, want a JSON array", txt)
	}
	if !strings.Contains(txt, "pr-review") || !strings.Contains(txt, "wiki-fetch") {
		t.Errorf("embedded vocabulary = %q, want the plugins/ file names (pr-review, wiki-fetch)", txt)
	}
	// Save only needs the cluster (the panel always renders); a document-mode
	// source names the export target, and the retired propose-new shortcut
	// stays gone.
	if testID(t, doc, "create-panel").Length() != 1 {
		t.Error("save panel missing with a template source configured")
	}
	if panel := testID(t, doc, "create-panel").Text(); !strings.Contains(panel, "github:golden-owner/golden-repo") {
		t.Errorf("save panel must name the export target when a document-mode source is configured: %q", panel)
	}
	if doc.Find(`[data-testid="propose-new-button"]`).Length() != 0 {
		t.Error("retired propose-new shortcut rendered with a template source configured")
	}
}

// TestComponent_TemplateNew_VocabularyFromClusterAndDeadForge pins the
// union contract (integration polish): the vocabulary is live-cluster
// template plugins ∪ the env source's plugins/ root, and a DEAD forge
// degrades to the cluster leg — it never empties the palette (the author
// falls back to free-text inputs only when BOTH legs yield nothing). The
// forge-positive leg is pinned by VocabularyEmbedded above.
func TestComponent_TemplateNew_VocabularyFromClusterAndDeadForge(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	deadURL := dead.URL
	dead.Close() // closed: every request is a connection refusal

	// Seed the live-cluster leg: a template whose prepare/gate/deploy plugin
	// names are the fleet's own (the fixture pr-review shape).
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	fake := fakectrl.NewClientBuilder().WithScheme(k8s.Scheme()).WithObjects(
		&v1alpha1.WorkflowTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "pr-review", Namespace: "harmostes"},
			Spec: v1alpha1.WorkflowTemplateSpec{
				Prepare: v1alpha1.PrepareSpec{Plugin: v1alpha1.PluginRef{Name: "workspace"}},
				Agent:   v1alpha1.AgentSpec{Gate: v1alpha1.GateRef{Plugin: v1alpha1.PluginRef{Name: "pr-review"}}},
				Deploy:  v1alpha1.DeploySpec{Plugin: v1alpha1.PluginRef{Name: "workspace"}},
			},
		},
	).Build()
	srv, err := New(fake, "harmostes", logger, nil, nil)
	if err != nil {
		t.Fatalf("server: %v", err)
	}
	srv.SetDevWriteEnabled(true)
	srv.SetTemplateSource(&TemplateSource{
		Host: "github", Owner: "golden-owner", Repo: "golden-repo",
		BaseBranch: "main", Path: "template.yaml",
		APIBase: deadURL,
	})

	req := httptest.NewRequest(http.MethodGet, "/templates/new", nil)
	req.Header.Set("X-Harmostes-Dev-User", "writer")
	vocab := srv.templatePluginVocabulary(req)
	if len(vocab) == 0 {
		t.Fatal("vocabulary is empty — the cluster leg must carry the palette when the forge is dead")
	}
	// The fixture world's pr-review template runs prepare=workspace,
	// gate=pr-review: the fleet's own plugins ARE the vocabulary.
	saw := map[string]bool{}
	for _, n := range vocab {
		saw[n] = true
	}
	if !saw["workspace"] || !saw["pr-review"] {
		t.Errorf("vocabulary = %v, want the live template's plugins (workspace, pr-review)", vocab)
	}
	for i := 1; i < len(vocab); i++ {
		if vocab[i-1] >= vocab[i] {
			t.Errorf("vocabulary not sorted+deduped: %v", vocab)
			break
		}
	}
}

// TestComponent_TemplateNew_ReaderRedirect: the page exists to author — a
// read-only identity is redirected to the library (the workflow form's exact
// posture); the CTA on the library page is likewise gated.
func TestComponent_TemplateNew_ReaderRedirect(t *testing.T) {
	h := newTemplateNewServer(t, nil)
	req, err := http.NewRequest(http.MethodGet, "/templates/new", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	// X-Forwarded-User is the non-authoritative fallback identity: it may
	// browse, never write (mayWrite).
	req.Header.Set("X-Forwarded-User", "browsing-mallory")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Errorf("GET /templates/new as reader: status %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/templates" {
		t.Errorf("redirect = %q, want /templates", loc)
	}
}
