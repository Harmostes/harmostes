package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	goquery "github.com/PuerkitoBio/goquery"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

// templateSaveTestDoc renders a minimal WorkflowTemplate document for the
// save tests (identity pinned to name, description the edited field).
func templateSaveTestDoc(t *testing.T, name, description string) string {
	t.Helper()
	doc := templateDocument{
		APIVersion: v1alpha1.SchemeGroupVersion.Identifier(),
		Kind:       "WorkflowTemplate",
		Metadata:   templateDocumentMeta{Name: name, Namespace: "harmostes"},
		Spec: v1alpha1.WorkflowTemplateSpec{
			Description: description,
			Prepare:     v1alpha1.PrepareSpec{Plugin: v1alpha1.PluginRef{Name: "workspace"}},
			Agent: v1alpha1.AgentSpec{
				Model: "test-model",
				Gate:  v1alpha1.GateRef{Plugin: v1alpha1.PluginRef{Name: "noop"}},
			},
			Deploy: v1alpha1.DeploySpec{Plugin: v1alpha1.PluginRef{Name: "noop"}},
		},
	}
	b, err := sigsyaml.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal document: %v", err)
	}
	return string(b)
}

// clusterNativeTemplate builds the human-driven class CR the save route
// serves: provenance label + owner, no Flux ownership labels.
func clusterNativeTemplate(name string) *v1alpha1.WorkflowTemplate {
	return &v1alpha1.WorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "harmostes",
			Annotations: map[string]string{v1alpha1.TemplateRevisionsAnnotation: "[]"},
			Labels: map[string]string{
				v1alpha1.OwnerLabel:      "alice",
				v1alpha1.ProvenanceLabel: v1alpha1.ProvenanceUI,
			},
		},
		Spec: v1alpha1.WorkflowTemplateSpec{
			Description: "old description",
			Prepare:     v1alpha1.PrepareSpec{Plugin: v1alpha1.PluginRef{Name: "workspace"}},
			Agent: v1alpha1.AgentSpec{
				Model: "test-model",
				Gate:  v1alpha1.GateRef{Plugin: v1alpha1.PluginRef{Name: "noop"}},
			},
			Deploy: v1alpha1.DeploySpec{Plugin: v1alpha1.PluginRef{Name: "noop"}},
		},
	}
}

// repoDeliveredTemplate builds the agentic-driven class CR: Flux owns it.
func repoDeliveredTemplate(name string) *v1alpha1.WorkflowTemplate {
	t := clusterNativeTemplate(name)
	t.Labels = map[string]string{
		v1alpha1.FluxKustomizationLabel:          "harmostes-templates",
		v1alpha1.FluxKustomizationNamespaceLabel: "flux-system",
	}
	t.Spec.Source = &v1alpha1.TemplateSourceSpec{Forge: "github", Repo: "Harmostes/templates", Path: "templates/x/template.yaml"}
	return t
}

// postTemplateSave drives POST /templates/{name}/save with a JSON body and
// identity headers.
func postTemplateSave(t *testing.T, s *Server, name string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var raw string
	switch v := body.(type) {
	case string:
		raw = v
	default:
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		raw = string(b)
	}
	req := httptest.NewRequest(http.MethodPost, "/templates/"+name+"/save", strings.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, req)
	return rec
}

func TestTemplateProvenanceOf(t *testing.T) {
	cases := []struct {
		name  string
		obj   *v1alpha1.WorkflowTemplate
		class string
		chip  string
		flux  string
	}{
		{
			name:  "ui-authored cluster-native",
			obj:   clusterNativeTemplate("t"),
			class: provenanceClusterNative,
			chip:  "ui-authored",
		},
		{
			name:  "flux-owned repo-delivered with declared source",
			obj:   repoDeliveredTemplate("t"),
			class: provenanceRepoDelivered,
			chip:  "repo: Harmostes/templates",
			flux:  "harmostes-templates",
		},
		{
			name: "flux-owned without source falls back to the flux owner",
			obj: func() *v1alpha1.WorkflowTemplate {
				tm := repoDeliveredTemplate("t")
				tm.Spec.Source = nil
				return tm
			}(),
			class: provenanceRepoDelivered,
			chip:  "repo: harmostes-templates",
			flux:  "harmostes-templates",
		},
		{
			name: "flux ownership wins over the provenance label (the class flip)",
			obj: func() *v1alpha1.WorkflowTemplate {
				tm := repoDeliveredTemplate("t")
				tm.Labels[v1alpha1.ProvenanceLabel] = v1alpha1.ProvenanceUI
				return tm
			}(),
			class: provenanceRepoDelivered,
			chip:  "repo: Harmostes/templates",
			flux:  "harmostes-templates",
		},
		{
			name:  "unlabelled legacy CR is unknown",
			obj:   &v1alpha1.WorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: "harmostes"}},
			class: provenanceUnknown,
			chip:  "unmanaged",
		},
		{
			name:  "nil template degrades to unknown",
			obj:   nil,
			class: provenanceUnknown,
			chip:  "unmanaged",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := templateProvenanceOf(tc.obj)
			if got.Class != tc.class {
				t.Errorf("class = %q, want %q", got.Class, tc.class)
			}
			if got.Chip != tc.chip {
				t.Errorf("chip = %q, want %q", got.Chip, tc.chip)
			}
			if got.FluxOwner != tc.flux {
				t.Errorf("fluxOwner = %q, want %q", got.FluxOwner, tc.flux)
			}
		})
	}
}

// TestTemplateSave_GuardChain pins every refusal of the save route in order
// and the happy path: a cluster-native template updates its spec, keeps
// every server-owned label and annotation, and answers JSON.
func TestTemplateSave_GuardChain(t *testing.T) {
	cn := clusterNativeTemplate("scratch-template")
	rd := repoDeliveredTemplate("repo-tmpl")
	legacy := &v1alpha1.WorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "legacy-tmpl", Namespace: "harmostes"}}
	s := workflowTestServer(cn, rd, legacy)

	// The base document is what the page rendered (the live spec); the
	// edited document changes the description.
	baseDoc := templateSaveTestDoc(t, "scratch-template", "old description")
	edited := templateSaveTestDoc(t, "scratch-template", "new description")
	saveBody := func(doc string) map[string]string {
		return map[string]string{"document": doc, "baseDocument": baseDoc}
	}

	// (a) Read-only identity: refused before anything else runs.
	rec := postTemplateSave(t, s, "scratch-template", saveBody(edited), map[string]string{"X-Forwarded-User": "reader"})
	if rec.Code != http.StatusForbidden {
		t.Errorf("read-only identity: status = %d, want 403", rec.Code)
	}

	// (b) Cross-origin refused.
	rec = postTemplateSave(t, s, "scratch-template", saveBody(edited),
		map[string]string{"X-Authentik-Username": "alice", "Origin": "https://evil.example"})
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin: status = %d, want 403", rec.Code)
	}

	// (c) Missing template → 404 (document valid and named for the route).
	missingDoc := templateSaveTestDoc(t, "missing", "x")
	rec = postTemplateSave(t, s, "missing", map[string]string{"document": missingDoc, "baseDocument": missingDoc}, aliceHeaders())
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing template: status = %d, want 404", rec.Code)
	}

	// (d) Repo-delivered (Flux-owned) → 409 naming the Flux owner; the CR
	// is untouched.
	rdBase := templateSaveTestDoc(t, "repo-tmpl", "old description")
	rdDoc := templateSaveTestDoc(t, "repo-tmpl", "should not land")
	rec = postTemplateSave(t, s, "repo-tmpl", map[string]string{"document": rdDoc, "baseDocument": rdBase}, aliceHeaders())
	if rec.Code != http.StatusConflict {
		t.Errorf("repo-delivered save: status = %d, want 409", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "harmostes-templates") {
		t.Errorf("repo-delivered refusal must name the Flux owner, got: %s", rec.Body.String())
	}
	var still v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "harmostes", Name: "repo-tmpl"}, &still); err != nil {
		t.Fatalf("get repo template: %v", err)
	}
	if still.Spec.Description == "should not land" {
		t.Error("repo-delivered template was modified despite the refusal")
	}

	// (e) Unknown/unmanaged legacy CR → 409, no save.
	legacyDoc := templateSaveTestDoc(t, "legacy-tmpl", "should not land")
	rec = postTemplateSave(t, s, "legacy-tmpl", map[string]string{"document": legacyDoc, "baseDocument": legacyDoc}, aliceHeaders())
	if rec.Code != http.StatusConflict {
		t.Errorf("unmanaged template save: status = %d, want 409", rec.Code)
	}

	// (f) Foreign owner → 404 (the template belongs to someone else).
	rec = postTemplateSave(t, s, "scratch-template", saveBody(edited),
		map[string]string{"X-Authentik-Username": "mallory"})
	if rec.Code != http.StatusNotFound {
		t.Errorf("foreign owner: status = %d, want 404", rec.Code)
	}

	// (g) Missing baseDocument → 400.
	rec = postTemplateSave(t, s, "scratch-template", map[string]string{"document": edited}, aliceHeaders())
	if rec.Code != http.StatusBadRequest {
		t.Errorf("missing baseDocument: status = %d, want 400", rec.Code)
	}
	// Base document naming another template → 400.
	wrongBase := templateSaveTestDoc(t, "other-name", "old description")
	rec = postTemplateSave(t, s, "scratch-template", map[string]string{"document": edited, "baseDocument": wrongBase}, aliceHeaders())
	if rec.Code != http.StatusBadRequest {
		t.Errorf("wrong base document: status = %d, want 400", rec.Code)
	}

	// (h) Malformed document / wrong name → 400.
	if rec = postTemplateSave(t, s, "scratch-template", map[string]string{"document": "not: [valid", "baseDocument": baseDoc}, aliceHeaders()); rec.Code != http.StatusBadRequest {
		t.Errorf("broken YAML: status = %d, want 400", rec.Code)
	}
	wrongName := templateSaveTestDoc(t, "other-name", "x")
	if rec = postTemplateSave(t, s, "scratch-template", map[string]string{"document": wrongName, "baseDocument": baseDoc}, aliceHeaders()); rec.Code != http.StatusBadRequest {
		t.Errorf("name mismatch: status = %d, want 400", rec.Code)
	}

	// (i) Identical document → 400 nothing to save.
	sameDoc := templateSaveTestDoc(t, "scratch-template", "old description")
	if rec = postTemplateSave(t, s, "scratch-template", map[string]string{"document": sameDoc, "baseDocument": baseDoc}, aliceHeaders()); rec.Code != http.StatusBadRequest {
		t.Errorf("identical document: status = %d, want 400", rec.Code)
	}

	// (j) Happy path: spec updated, labels + annotations preserved, JSON
	// answer carries the new resourceVersion.
	rec = postTemplateSave(t, s, "scratch-template", saveBody(edited), aliceHeaders())
	if rec.Code != http.StatusOK {
		t.Fatalf("save: status = %d, want 200 — body: %s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("save response not JSON: %v", err)
	}
	if out["redirect"] != "/templates/scratch-template" {
		t.Errorf("redirect = %q, want /templates/scratch-template", out["redirect"])
	}
	var saved v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "harmostes", Name: "scratch-template"}, &saved); err != nil {
		t.Fatalf("get saved template: %v", err)
	}
	if saved.Spec.Description != "new description" {
		t.Errorf("saved description = %q, want the edited value", saved.Spec.Description)
	}
	if saved.Labels[v1alpha1.OwnerLabel] != "alice" || saved.Labels[v1alpha1.ProvenanceLabel] != v1alpha1.ProvenanceUI {
		t.Errorf("server-owned labels were not preserved: %v", saved.Labels)
	}
	if _, ok := saved.Annotations[v1alpha1.TemplateRevisionsAnnotation]; !ok {
		t.Error("revision history annotation was not preserved across the save")
	}
	if out["resourceVersion"] == "" || out["resourceVersion"] == cn.ResourceVersion {
		t.Errorf("resourceVersion did not advance: before %q after %q", cn.ResourceVersion, out["resourceVersion"])
	}

	// (k) Stale base (another writer moved the spec after this editor
	// loaded) → 409 and the newer value survives.
	secondEdit := templateSaveTestDoc(t, "scratch-template", "third description")
	rec = postTemplateSave(t, s, "scratch-template", map[string]string{"document": secondEdit, "baseDocument": baseDoc}, aliceHeaders())
	if rec.Code != http.StatusConflict {
		t.Errorf("stale base: status = %d, want 409", rec.Code)
	}
	var afterConflict v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "harmostes", Name: "scratch-template"}, &afterConflict); err != nil {
		t.Fatalf("get after conflict: %v", err)
	}
	if afterConflict.Spec.Description != "new description" {
		t.Errorf("stale save overwrote the newer spec: description = %q", afterConflict.Spec.Description)
	}
}

// TestTemplateSave_AdminBypassesOwner pinpoints the admin exception: an
// admin identity may save another owner's cluster-native template.
func TestTemplateSave_AdminBypassesOwner(t *testing.T) {
	cn := clusterNativeTemplate("scratch-template")
	s := workflowTestServer(cn)
	s.SetAdminGroups([]string{"ops"})
	edited := templateSaveTestDoc(t, "scratch-template", "admin edit")

	baseDoc := templateSaveTestDoc(t, "scratch-template", "old description")
	rec := postTemplateSave(t, s, "scratch-template",
		map[string]string{"document": edited, "baseDocument": baseDoc},
		map[string]string{"X-Authentik-Username": "operator", "X-Authentik-Groups": "ops"})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin save: status = %d, want 200 — body: %s", rec.Code, rec.Body.String())
	}
}

// TestTemplateDetail_ClusterNativeWithSource_HidesPropose pins the class gate
// on the detail page's panels: a cluster-native template that already
// declares spec.source (the export window — before Flux adopts it) must
// still be saveable in-cluster and must NOT render the propose escape hatch.
// The CLASS decides the surface, not the presence of a source.
func TestTemplateDetail_ClusterNativeWithSource_HidesPropose(t *testing.T) {
	tmpl := clusterNativeTemplate("exporting-template")
	tmpl.Spec.Source = &v1alpha1.TemplateSourceSpec{
		Forge: "github", Repo: "Harmostes/templates", Path: "templates/exporting-template/template.yaml",
	}
	s := workflowTestServer(tmpl)
	s.SetTemplateSource(&TemplateSource{
		Host: "github", Owner: "Harmostes", Repo: "templates", BaseBranch: "main",
		Path: "template.yaml", ValuesKey: "templates",
	})

	req := httptest.NewRequest(http.MethodGet, "/templates/exporting-template", nil)
	req.Header.Set("X-Authentik-Username", "alice")
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET detail: status = %d, want 200", rec.Code)
	}
	// Parse the DOM rather than substring-match the body: the page's own
	// scripts mention these selectors, so Contains would see the script
	// text (the #1113 conflict script queries the propose panel by testid).
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rec.Body.String()))
	if err != nil {
		t.Fatalf("parse detail page: %v", err)
	}
	if doc.Find(`[data-testid="save-panel"]`).Length() != 1 {
		t.Error("cluster-native template with spec.source rendered no save panel")
	}
	if doc.Find(`[data-testid="propose-panel"]`).Length() != 0 {
		t.Error("cluster-native template rendered the propose panel — the class gate must keep the escape hatch on repo-delivered only")
	}
	// #1112: the configured env source is VALUES-mode — a new file has no
	// values entry to occupy, so the export affordance must be ABSENT (the
	// route refuses 400 naming document-mode; the page hides the button).
	if doc.Find(`[data-testid="test-panel"]`).Length() != 1 {
		t.Error("cluster-native template rendered no test panel")
	}
	if doc.Find(`[data-testid="export-panel"]`).Length() != 0 {
		t.Error("export panel rendered with a values-mode env source — a new template has no values entry to occupy")
	}
}

// TestTemplateDetail_ClusterNativeDocumentSource_ShowsExport: a
// document-mode env source can host the exported file — the export panel
// renders and names the target.
func TestTemplateDetail_ClusterNativeDocumentSource_ShowsExport(t *testing.T) {
	tmpl := clusterNativeTemplate("exporting-template")
	s := workflowTestServer(tmpl)
	s.SetTemplateSource(&TemplateSource{
		Host: "github", Owner: "Harmostes", Repo: "templates", BaseBranch: "main",
		Path: "",
	})

	req := httptest.NewRequest(http.MethodGet, "/templates/exporting-template", nil)
	req.Header.Set("X-Authentik-Username", "alice")
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET detail: status = %d, want 200", rec.Code)
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rec.Body.String()))
	if err != nil {
		t.Fatalf("parse detail page: %v", err)
	}
	if doc.Find(`[data-testid="export-panel"]`).Length() != 1 {
		t.Error("export panel missing with a document-mode env source")
	}
	if !strings.Contains(doc.Text(), "github:Harmostes/templates") {
		t.Error("export panel does not name the configured source")
	}
}
