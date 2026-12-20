package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

// revertableTemplate builds a cluster-native CR with two recorded revisions:
// r1 = "revision one" (the past), r2 = the live head "revision two".
func revertableTemplate(name string) *v1alpha1.WorkflowTemplate {
	cn := clusterNativeTemplate(name)
	cn.Spec.Description = "revision two"
	past := cn.Spec
	past.Description = "revision one"
	revs := []v1alpha1.TemplateRevision{
		{Rev: 1, Description: "first shape", Spec: past},
		{Rev: 2, Description: "head — revision two", Spec: cn.Spec},
	}
	raw, _ := json.Marshal(revs)
	cn.Annotations = map[string]string{v1alpha1.TemplateRevisionsAnnotation: string(raw)}
	return cn
}

func postTemplateRevert(t *testing.T, s *Server, name string, body any, headers map[string]string) *httptest.ResponseRecorder {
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
	req := httptest.NewRequest(http.MethodPost, "/templates/"+name+"/revert", strings.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, req)
	return rec
}

// TestTemplateRevert_GuardChain pins every refusal of the revert route in
// order and the happy path: a cluster-native template's spec is written back
// from a recorded revision (a NEW CR write appending a revision — the
// recorded history annotation is never rewritten), labels survive, the
// response redirects to the page.
func TestTemplateRevert_GuardChain(t *testing.T) {
	cn := revertableTemplate("scratch-template")
	rd := repoDeliveredTemplate("repo-tmpl")
	legacy := &v1alpha1.WorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "legacy-tmpl", Namespace: "harmostes"}}
	s := workflowTestServer(cn, rd, legacy)

	// (a) Read-only identity: refused before anything else runs.
	if rec := postTemplateRevert(t, s, "scratch-template", map[string]int{"rev": 1}, map[string]string{"X-Forwarded-User": "reader"}); rec.Code != http.StatusForbidden {
		t.Errorf("read-only identity: status = %d, want 403", rec.Code)
	}
	// (b) Cross-origin refused.
	if rec := postTemplateRevert(t, s, "scratch-template", map[string]int{"rev": 1},
		map[string]string{"X-Authentik-Username": "alice", "Origin": "https://evil.example"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin: status = %d, want 403", rec.Code)
	}
	// (c) Missing/invalid rev → 400.
	for _, body := range []string{`{}`, `{"rev":0}`, `not json`} {
		if rec := postTemplateRevert(t, s, "scratch-template", body, aliceHeaders()); rec.Code != http.StatusBadRequest {
			t.Errorf("bad rev body %q: status = %d, want 400", body, rec.Code)
		}
	}
	// (d) Missing template → 404.
	if rec := postTemplateRevert(t, s, "missing", map[string]int{"rev": 1}, aliceHeaders()); rec.Code != http.StatusNotFound {
		t.Errorf("missing template: status = %d, want 404", rec.Code)
	}
	// (e) Repo-delivered (Flux-owned) → 409 naming the Flux owner; CR untouched.
	if rec := postTemplateRevert(t, s, "repo-tmpl", map[string]int{"rev": 1}, aliceHeaders()); rec.Code != http.StatusConflict {
		t.Errorf("repo-delivered revert: status = %d, want 409", rec.Code)
	} else if !strings.Contains(rec.Body.String(), "harmostes-templates") {
		t.Errorf("repo-delivered refusal must name the Flux owner: %s", rec.Body.String())
	}
	var rdAfter v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "harmostes", Name: "repo-tmpl"}, &rdAfter); err != nil {
		t.Fatalf("get repo template: %v", err)
	}
	if rdAfter.Spec.Description == "revision one" {
		t.Error("repo-delivered template was reverted despite the Flux refusal")
	}
	// (f) Unknown/unmanaged legacy CR → 409.
	if rec := postTemplateRevert(t, s, "legacy-tmpl", map[string]int{"rev": 1}, aliceHeaders()); rec.Code != http.StatusConflict {
		t.Errorf("unmanaged revert: status = %d, want 409", rec.Code)
	}
	// (g) Foreign owner → 404 (the template belongs to someone else).
	if rec := postTemplateRevert(t, s, "scratch-template", map[string]int{"rev": 1},
		map[string]string{"X-Authentik-Username": "mallory"}); rec.Code != http.StatusNotFound {
		t.Errorf("foreign owner: status = %d, want 404", rec.Code)
	}
	// (h) Out-of-range revision → 404.
	if rec := postTemplateRevert(t, s, "scratch-template", map[string]int{"rev": 9}, aliceHeaders()); rec.Code != http.StatusNotFound {
		t.Errorf("unknown revision: status = %d, want 404", rec.Code)
	}
	// (i) The head revision is not a revert — nothing would change.
	if rec := postTemplateRevert(t, s, "scratch-template", map[string]int{"rev": 2}, aliceHeaders()); rec.Code != http.StatusBadRequest {
		t.Errorf("head revision: status = %d, want 400", rec.Code)
	}

	// (j) Happy path: spec = r1's spec; the history annotation is untouched
	// (no rewrite — the history recorder appends the next revision when it
	// reconciles the CR write); labels survive; JSON redirect.
	var before v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "harmostes", Name: "scratch-template"}, &before); err != nil {
		t.Fatalf("get before revert: %v", err)
	}
	annotationBefore := before.Annotations[v1alpha1.TemplateRevisionsAnnotation]
	rec := postTemplateRevert(t, s, "scratch-template", map[string]int{"rev": 1}, aliceHeaders())
	if rec.Code != http.StatusOK {
		t.Fatalf("revert: status = %d, want 200 — body: %s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("revert response not JSON: %v", err)
	}
	if out["redirect"] != "/templates/scratch-template" {
		t.Errorf("redirect = %q, want /templates/scratch-template", out["redirect"])
	}
	var after v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "harmostes", Name: "scratch-template"}, &after); err != nil {
		t.Fatalf("get after revert: %v", err)
	}
	if after.Spec.Description != "revision one" {
		t.Errorf("reverted spec description = %q, want revision one", after.Spec.Description)
	}
	if after.Spec.Agent.Model != "test-model" || after.Spec.Prepare.Plugin.Name != "workspace" {
		t.Errorf("reverted spec drifted: %+v", after.Spec)
	}
	if got := after.Annotations[v1alpha1.TemplateRevisionsAnnotation]; got != annotationBefore {
		t.Errorf("revert rewrote the history annotation:\nbefore %s\nafter  %s", annotationBefore, got)
	}
	if after.Labels[v1alpha1.OwnerLabel] != "alice" || after.Labels[v1alpha1.ProvenanceLabel] != v1alpha1.ProvenanceUI {
		t.Errorf("server-owned labels were not preserved: %v", after.Labels)
	}
	// After the revert the synthetic head (rev 3 = r1's spec) IS the head —
	// reverting to it is refused; reverting back to r2 works (history is
	// forward-only, nothing was lost).
	if rec := postTemplateRevert(t, s, "scratch-template", map[string]int{"rev": 3}, aliceHeaders()); rec.Code != http.StatusBadRequest {
		t.Errorf("reverting to the synthetic head: status = %d, want 400", rec.Code)
	}
	if rec := postTemplateRevert(t, s, "scratch-template", map[string]int{"rev": 2}, aliceHeaders()); rec.Code != http.StatusOK {
		t.Fatalf("revert back to r2: status = %d, want 200 — body: %s", rec.Code, rec.Body.String())
	}
	if err := s.k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "harmostes", Name: "scratch-template"}, &after); err != nil {
		t.Fatalf("get after second revert: %v", err)
	}
	if after.Spec.Description != "revision two" {
		t.Errorf("revert back to r2 description = %q, want revision two", after.Spec.Description)
	}
}

// TestTemplateRevert_AdminBypassesOwner pinpoints the admin exception: an
// admin identity may revert another owner's cluster-native template.
func TestTemplateRevert_AdminBypassesOwner(t *testing.T) {
	cn := revertableTemplate("scratch-template")
	s := workflowTestServer(cn)
	s.SetAdminGroups([]string{"ops"})
	rec := postTemplateRevert(t, s, "scratch-template", map[string]int{"rev": 1},
		map[string]string{"X-Authentik-Username": "operator", "X-Authentik-Groups": "ops"})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin revert: status = %d, want 200 — body: %s", rec.Code, rec.Body.String())
	}
	var after v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "harmostes", Name: "scratch-template"}, &after); err != nil {
		t.Fatalf("get after admin revert: %v", err)
	}
	if after.Spec.Description != "revision one" {
		t.Errorf("admin revert description = %q, want revision one", after.Spec.Description)
	}
}
