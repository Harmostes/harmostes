//go:build integration

package integration

// The editing-arc slice 4 acceptance (#1114): the revision-revert route
// writes a PRIOR recorded revision's spec back as a plain CR update against
// a REAL apiserver — the recorded history annotation is untouched (no
// rewrite) and the existing template history recorder then APPENDS the new
// revision (a forward move whose spec equals the chosen past one).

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

func TestUITemplateRevertAcceptedByRealAPIserver(t *testing.T) {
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

	pastSpec := v1alpha1.WorkflowTemplateSpec{
		Description: "revision one",
		Prepare:     v1alpha1.PrepareSpec{Plugin: v1alpha1.PluginRef{Name: "workspace"}},
		Agent:       v1alpha1.AgentSpec{Model: "old-model", Gate: v1alpha1.GateRef{Plugin: v1alpha1.PluginRef{Name: "noop"}}},
		Deploy:      v1alpha1.DeploySpec{Plugin: v1alpha1.PluginRef{Name: "noop"}},
	}
	headSpec := pastSpec
	headSpec.Description = "revision two"
	headSpec.Agent.Model = "new-model"
	revs := []v1alpha1.TemplateRevision{
		{Rev: 1, Description: "first shape", Spec: pastSpec},
		{Rev: 2, Description: "head — revision two", Spec: headSpec},
	}
	rawRevs, err := json.Marshal(revs)
	if err != nil {
		t.Fatalf("marshal revisions: %v", err)
	}
	seed := &v1alpha1.WorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cluster-native-revert",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.OwnerLabel:      ui.DevOwnerPrefix + "writer",
				v1alpha1.ProvenanceLabel: v1alpha1.ProvenanceUI,
			},
			Annotations: map[string]string{v1alpha1.TemplateRevisionsAnnotation: string(rawRevs)},
		},
		Spec: headSpec,
	}
	if err := c.Create(ctx, seed); err != nil {
		t.Fatalf("seed cluster-native template: %v", err)
	}

	revert := func(rev int) *http.Response {
		t.Helper()
		body, _ := json.Marshal(map[string]int{"rev": rev})
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/templates/cluster-native-revert/revert", strings.NewReader(string(body)))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Harmostes-Dev-User", "writer")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST revert: %v", err)
		}
		return res
	}

	// Happy path: the real apiserver accepts the update; spec = r1's spec.
	res := revert(1)
	body := readAll(res)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("revert = %d, want 200 — body: %s", res.StatusCode, body)
	}
	var stored v1alpha1.WorkflowTemplate
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "cluster-native-revert"}, &stored); err != nil {
		t.Fatalf("stored template not readable: %v", err)
	}
	if stored.Spec.Description != "revision one" || stored.Spec.Agent.Model != "old-model" {
		t.Errorf("reverted spec = %q/%q, want revision one/old-model", stored.Spec.Description, stored.Spec.Agent.Model)
	}
	if stored.Labels[v1alpha1.OwnerLabel] != ui.DevOwnerPrefix+"writer" || stored.Labels[v1alpha1.ProvenanceLabel] != v1alpha1.ProvenanceUI {
		t.Errorf("server-owned labels not preserved: %v", stored.Labels)
	}
	// No history rewrite: the annotation still holds exactly the two
	// recorded revisions (the revert route only writes the spec).
	if got := stored.Annotations[v1alpha1.TemplateRevisionsAnnotation]; got != string(rawRevs) {
		t.Errorf("revert rewrote the recorded history:\nwant %s\ngot  %s", string(rawRevs), got)
	}

	// The existing history recorder appends the reverted spec as a NEW
	// revision: [r1, r2, r3(r1's spec)] — no old entry rewritten.
	rec := &controller.TemplateHistoryReconciler{Client: c}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "cluster-native-revert"}}); err != nil {
		t.Fatalf("history recorder reconcile: %v", err)
	}
	var withRev v1alpha1.WorkflowTemplate
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "cluster-native-revert"}, &withRev); err != nil {
		t.Fatalf("get template after recorder: %v", err)
	}
	var appended []v1alpha1.TemplateRevision
	if err := json.Unmarshal([]byte(withRev.Annotations[v1alpha1.TemplateRevisionsAnnotation]), &appended); err != nil {
		t.Fatalf("revisions annotation: %v", err)
	}
	if len(appended) != 3 {
		t.Fatalf("appended revisions = %d, want 3 (the revert is a forward move)", len(appended))
	}
	if appended[0].Spec.Description != "revision one" || appended[1].Spec.Description != "revision two" {
		t.Errorf("recorded history was rewritten: %+v", appended)
	}
	if appended[2].Rev != 3 || appended[2].Spec.Description != "revision one" || appended[2].Spec.Agent.Model != "old-model" {
		t.Errorf("new head revision = %+v, want rev 3 carrying r1's spec", appended[2])
	}

	// Repo-delivered (Flux-owned) is refused loudly naming the owner.
	repo := &v1alpha1.WorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "repo-delivered-revert",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.FluxKustomizationLabel:          "harmostes-templates",
				v1alpha1.FluxKustomizationNamespaceLabel: "flux-system",
			},
		},
		Spec: headSpec,
	}
	if err := c.Create(ctx, repo); err != nil {
		t.Fatalf("seed repo-delivered template: %v", err)
	}
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/templates/repo-delivered-revert/revert", strings.NewReader(`{"rev":1}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Harmostes-Dev-User", "writer")
	res2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("POST repo-delivered revert: %v", err)
	}
	body2 := readAll(res2)
	_ = res2.Body.Close()
	if res2.StatusCode != http.StatusConflict {
		t.Errorf("repo-delivered revert = %d, want 409 — body: %s", res2.StatusCode, body2)
	}
	if !strings.Contains(body2, "harmostes-templates") {
		t.Errorf("repo-delivered refusal must name the Flux owner: %s", body2)
	}

	// A foreign owner → 404; an out-of-range revision → 404.
	req3, _ := http.NewRequest(http.MethodPost, ts.URL+"/templates/cluster-native-revert/revert", strings.NewReader(`{"rev":1}`))
	req3.Header.Set("Content-Type", "application/json")
	req3.Header.Set("X-Harmostes-Dev-User", "someoneelse")
	res3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("POST foreign revert: %v", err)
	}
	_ = res3.Body.Close()
	if res3.StatusCode != http.StatusNotFound {
		t.Errorf("foreign-owner revert = %d, want 404", res3.StatusCode)
	}
	if res4 := revert(99); res4.StatusCode != http.StatusNotFound {
		_ = res4.Body.Close()
		t.Errorf("unknown revision revert = %d, want 404", res4.StatusCode)
	} else {
		_ = res4.Body.Close()
	}
}
