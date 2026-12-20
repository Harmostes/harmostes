package ui

// Unit tier for the cluster-native template create route (#1112, ADR-0012
// amendments 2026-12-16): new-file authoring lands a WorkflowTemplate CR
// first. The guard chain mirrors the lifecycle routes; ownership and
// provenance are SERVER-OWNED labels by construction (the document's own
// metadata.labels/namespace are never copied onto the CR).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

// createTemplateTestDoc renders a minimal WorkflowTemplate document for the
// create tests.
func createTemplateTestDoc(name, description string) string {
	return fmt.Sprintf(`apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: %s
spec:
  description: %s
  prepare:
    plugin:
      name: workspace
  agent:
    gate:
      plugin:
        name: noop
  deploy:
    plugin:
      name: noop
`, name, description)
}

// postTemplateCreate drives POST /templates/new with a JSON body and
// identity headers through the REAL route table (auth middleware included).
func postTemplateCreate(t *testing.T, s *Server, body any, headers map[string]string) *httptest.ResponseRecorder {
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
	req := httptest.NewRequest(http.MethodPost, "/templates/new", strings.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, req)
	return rec
}

// TestTemplateCreate_GuardChain pins every refusal of the create route in
// order and the happy path: the CR lands with the server-owned owner +
// provenance labels, the document's own metadata is ignored, and a second
// create of the same name is a 409.
func TestTemplateCreate_GuardChain(t *testing.T) {
	s := workflowTestServer()

	doc := createTemplateTestDoc("fresh-template", "fresh description")

	// (a) Read-only identity: refused before anything else runs.
	rec := postTemplateCreate(t, s, map[string]string{"document": doc}, map[string]string{"X-Forwarded-User": "reader"})
	if rec.Code != http.StatusForbidden {
		t.Errorf("read-only identity: status = %d, want 403", rec.Code)
	}

	// (b) Cross-origin refused.
	rec = postTemplateCreate(t, s, map[string]string{"document": doc},
		map[string]string{"X-Authentik-Username": "alice", "Origin": "https://evil.example"})
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin: status = %d, want 403", rec.Code)
	}

	// (c) Missing / malformed body.
	if rec = postTemplateCreate(t, s, "", aliceHeaders()); rec.Code != http.StatusBadRequest {
		t.Errorf("empty body: status = %d, want 400", rec.Code)
	}
	if rec = postTemplateCreate(t, s, `{"document":"   "}`, aliceHeaders()); rec.Code != http.StatusBadRequest {
		t.Errorf("blank document: status = %d, want 400", rec.Code)
	}

	// (d) Document validation: YAML, kind, self-naming, DNS name + length.
	if rec = postTemplateCreate(t, s, map[string]string{"document": "not: [valid"}, aliceHeaders()); rec.Code != http.StatusBadRequest {
		t.Errorf("broken YAML: status = %d, want 400", rec.Code)
	}
	wrongKind := `apiVersion: harmostes.dev/v1alpha1
kind: Workflow
metadata:
  name: fresh
spec: {}
`
	if rec = postTemplateCreate(t, s, map[string]string{"document": wrongKind}, aliceHeaders()); rec.Code != http.StatusBadRequest {
		t.Errorf("wrong kind: status = %d, want 400", rec.Code)
	}
	if rec = postTemplateCreate(t, s, map[string]string{"document": "apiVersion: harmostes.dev/v1alpha1\nkind: WorkflowTemplate\nspec: {}\n"}, aliceHeaders()); rec.Code != http.StatusBadRequest {
		t.Errorf("missing name: status = %d, want 400", rec.Code)
	}
	long := strings.Repeat("a", 64)
	for _, bad := range []string{"Bad_Name", "-lead", "fresh template", long} {
		if rec = postTemplateCreate(t, s, map[string]string{"document": createTemplateTestDoc(bad, "x")}, aliceHeaders()); rec.Code != http.StatusBadRequest {
			t.Errorf("invalid name %q: status = %d, want 400", bad, rec.Code)
		}
	}

	// Nothing above may have created anything.
	var list v1alpha1.WorkflowTemplateList
	if err := s.k8sClient.List(context.Background(), &list, client.InNamespace("harmostes")); err != nil {
		t.Fatalf("list templates: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("a refused create stored a CR: %v", list.Items)
	}

	// (e) Happy path: the CR lands with the server-owned labels. The
	// document's own metadata (namespace + spoofed labels) is IGNORED —
	// ownership and provenance can never come from the client document.
	spoofed := `apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: fresh-template
  namespace: some-other-namespace
  labels:
    harmostes.dev/owner: mallory
    harmostes.dev/provenance: tampered
    extra: nope
spec:
  description: fresh description
  prepare:
    plugin:
      name: workspace
  agent:
    gate:
      plugin:
        name: noop
  deploy:
    plugin:
      name: noop
`
	rec = postTemplateCreate(t, s, map[string]string{"document": spoofed}, aliceHeaders())
	if rec.Code != http.StatusOK {
		t.Fatalf("create: status = %d, want 200 — body: %s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("create response not JSON: %v", err)
	}
	if out["redirect"] != "/templates/fresh-template" || out["name"] != "fresh-template" {
		t.Errorf("create response = %v, want redirect /templates/fresh-template", out)
	}
	var created v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "harmostes", Name: "fresh-template"}, &created); err != nil {
		t.Fatalf("created template not readable in the server namespace: %v", err)
	}
	if created.Spec.Description != "fresh description" {
		t.Errorf("stored description = %q, want the document's spec", created.Spec.Description)
	}
	if created.Labels[v1alpha1.OwnerLabel] != "alice" {
		t.Errorf("owner label = %q, want the authenticated identity (alice)", created.Labels[v1alpha1.OwnerLabel])
	}
	if created.Labels[v1alpha1.ProvenanceLabel] != v1alpha1.ProvenanceUI {
		t.Errorf("provenance label = %q, want %q", created.Labels[v1alpha1.ProvenanceLabel], v1alpha1.ProvenanceUI)
	}
	if _, ok := created.Labels["extra"]; ok || len(created.Labels) != 2 {
		t.Errorf("document metadata labels leaked onto the CR: %v", created.Labels)
	}
	if templateProvenanceOf(&created).Class != provenanceClusterNative {
		t.Errorf("created template class = %q, want cluster-native", templateProvenanceOf(&created).Class)
	}

	// (f) A second create of the same name → 409 naming the existing page.
	rec = postTemplateCreate(t, s, map[string]string{"document": doc}, aliceHeaders())
	if rec.Code != http.StatusConflict {
		t.Errorf("duplicate create: status = %d, want 409", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "already exists") {
		t.Errorf("duplicate refusal must name the conflict: %s", rec.Body.String())
	}
}

// TestTemplateCreate_DevIdentityOwnerPrefix pins the #413 rule: a dev
// identity is structurally unable to occupy a real user's owner label — the
// stamped owner carries DevOwnerPrefix, the same as the workflow create route.
func TestTemplateCreate_DevIdentityOwnerPrefix(t *testing.T) {
	s := workflowTestServer()
	s.SetDevWriteEnabled(true)

	doc := createTemplateTestDoc("dev-owned", "dev owned")
	rec := postTemplateCreate(t, s, map[string]string{"document": doc},
		map[string]string{"X-Harmostes-Dev-User": "devuser"})
	if rec.Code != http.StatusOK {
		t.Fatalf("dev create: status = %d, want 200 — body: %s", rec.Code, rec.Body.String())
	}
	var created v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "harmostes", Name: "dev-owned"}, &created); err != nil {
		t.Fatalf("created template not readable: %v", err)
	}
	if want := DevOwnerPrefix + "devuser"; created.Labels[v1alpha1.OwnerLabel] != want {
		t.Errorf("dev identity owner label = %q, want %q", created.Labels[v1alpha1.OwnerLabel], want)
	}
}
