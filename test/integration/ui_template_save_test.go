//go:build integration

package integration

// The editing-arc slice 1 acceptance (#1111): the cluster-native save route
// writes a WorkflowTemplate CR against a REAL apiserver — the CRD schema
// validates the nested spec the fake clientset is blind to — preserves the
// server-owned labels/annotations, and the template history recorder then
// appends the saved spec as a revision (the existing recorder is the
// revision store; no new one).

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/controller"
	"github.com/Harmostes/harmostes/internal/ui"
)

func TestUITemplateSaveClusterNativeAcceptedByRealAPIserver(t *testing.T) {
	c := startEnv(t)
	ctx := context.Background()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := ui.New(c, "default", logger, nil, nil)
	if err != nil {
		t.Fatalf("ui server: %v", err)
	}
	s.SetDevWriteEnabled(true)
	ts := httptest.NewServer(s.Routes())
	defer ts.Close()

	// Seed a cluster-native template owned by the dev writer identity
	// (dev identities carry the dev- owner prefix, #413).
	seed := &v1alpha1.WorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cluster-native-acceptance",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.OwnerLabel:      ui.DevOwnerPrefix + "writer",
				v1alpha1.ProvenanceLabel: v1alpha1.ProvenanceUI,
			},
		},
		Spec: v1alpha1.WorkflowTemplateSpec{
			Description: "cluster-native before save",
			Prepare:     v1alpha1.PrepareSpec{Plugin: v1alpha1.PluginRef{Name: "workspace"}},
			Agent:       v1alpha1.AgentSpec{Model: "test-model", Gate: v1alpha1.GateRef{Plugin: v1alpha1.PluginRef{Name: "noop"}}},
			Deploy:      v1alpha1.DeploySpec{Plugin: v1alpha1.PluginRef{Name: "noop"}},
		},
	}
	if err := c.Create(ctx, seed); err != nil {
		t.Fatalf("seed cluster-native template: %v", err)
	}

	// The edited document (nested spec so the apiserver validates it).
	editedDoc := `apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: cluster-native-acceptance
  namespace: default
spec:
  description: cluster-native after save
  prepare:
    plugin:
      name: workspace
  agent:
    model: test-model
    gate:
      plugin:
        name: noop
  deploy:
    plugin:
      name: noop
`
	save := func(doc, rv string) *http.Response {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"document": doc, "resourceVersion": rv})
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/templates/cluster-native-acceptance/save", strings.NewReader(string(body)))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Harmostes-Dev-User", "writer")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST save: %v", err)
		}
		return res
	}

	// Happy path: the real apiserver accepts the update.
	res := save(editedDoc, seed.ResourceVersion)
	body := readAll(res)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("save = %d, want 200 — body: %s", res.StatusCode, body)
	}

	var stored v1alpha1.WorkflowTemplate
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "cluster-native-acceptance"}, &stored); err != nil {
		t.Fatalf("stored template not readable: %v", err)
	}
	if stored.Spec.Description != "cluster-native after save" {
		t.Errorf("stored description = %q, want the saved value", stored.Spec.Description)
	}
	if stored.Labels[v1alpha1.OwnerLabel] != ui.DevOwnerPrefix+"writer" || stored.Labels[v1alpha1.ProvenanceLabel] != v1alpha1.ProvenanceUI {
		t.Errorf("server-owned labels not preserved: %v", stored.Labels)
	}
	if stored.ResourceVersion == seed.ResourceVersion {
		t.Error("resourceVersion did not advance on the save")
	}

	// The existing template history recorder appends the saved spec as a
	// revision — no new store, the CR write IS the save.
	rec := &controller.TemplateHistoryReconciler{Client: c}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "cluster-native-acceptance"}}); err != nil {
		t.Fatalf("history recorder reconcile: %v", err)
	}
	var withRev v1alpha1.WorkflowTemplate
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "cluster-native-acceptance"}, &withRev); err != nil {
		t.Fatalf("get template after recorder: %v", err)
	}
	raw := withRev.Annotations[v1alpha1.TemplateRevisionsAnnotation]
	if raw == "" {
		t.Fatal("history recorder appended no revision for the saved spec")
	}
	var revs []v1alpha1.TemplateRevision
	if err := json.Unmarshal([]byte(raw), &revs); err != nil {
		t.Fatalf("revisions annotation: %v", err)
	}
	if len(revs) == 0 || revs[len(revs)-1].Spec.Description != "cluster-native after save" {
		t.Errorf("head revision does not carry the saved spec: %+v", revs)
	}

	// Stale resourceVersion against the real apiserver → 409, untouched.
	res2 := save(editedDoc, seed.ResourceVersion)
	_ = readAll(res2)
	_ = res2.Body.Close()
	if res2.StatusCode != http.StatusConflict {
		t.Errorf("stale resourceVersion save = %d, want 409", res2.StatusCode)
	}

	// Repo-delivered (Flux-owned) → refused loudly naming the owner; the
	// CR is untouched.
	repo := &v1alpha1.WorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "repo-delivered-acceptance",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.FluxKustomizationLabel:          "harmostes-templates",
				v1alpha1.FluxKustomizationNamespaceLabel: "flux-system",
			},
		},
		Spec: v1alpha1.WorkflowTemplateSpec{
			Description: "repo-delivered before save",
			Prepare:     v1alpha1.PrepareSpec{Plugin: v1alpha1.PluginRef{Name: "workspace"}},
			Agent:       v1alpha1.AgentSpec{Gate: v1alpha1.GateRef{Plugin: v1alpha1.PluginRef{Name: "noop"}}},
			Deploy:      v1alpha1.DeploySpec{Plugin: v1alpha1.PluginRef{Name: "noop"}},
		},
	}
	if err := c.Create(ctx, repo); err != nil {
		t.Fatalf("seed repo-delivered template: %v", err)
	}
	repoDoc := strings.Replace(editedDoc, "cluster-native-acceptance", "repo-delivered-acceptance", 1)
	repoDoc = strings.Replace(repoDoc, "cluster-native after save", "must not land", 1)
	body2, _ := json.Marshal(map[string]string{"document": repoDoc, "resourceVersion": repo.ResourceVersion})
	req3, _ := http.NewRequest(http.MethodPost, ts.URL+"/templates/repo-delivered-acceptance/save", strings.NewReader(string(body2)))
	req3.Header.Set("Content-Type", "application/json")
	req3.Header.Set("X-Harmostes-Dev-User", "writer")
	res3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("POST repo-delivered save: %v", err)
	}
	body3 := readAll(res3)
	_ = res3.Body.Close()
	if res3.StatusCode != http.StatusConflict {
		t.Errorf("repo-delivered save = %d, want 409 — body: %s", res3.StatusCode, body3)
	}
	if !strings.Contains(body3, "harmostes-templates") {
		t.Errorf("repo-delivered refusal must name the Flux owner, got: %s", body3)
	}
	var repoAfter v1alpha1.WorkflowTemplate
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "repo-delivered-acceptance"}, &repoAfter); err != nil {
		t.Fatalf("get repo-delivered template: %v", err)
	}
	if repoAfter.Spec.Description != "repo-delivered before save" {
		t.Error("repo-delivered template was modified despite the Flux refusal")
	}
}
