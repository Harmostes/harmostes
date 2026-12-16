//go:build integration

package integration

// The canvas test-loop acceptance (#1087): the specShape create path builds
// a template-less EXPLICIT workflow (Spec.Prepare/Agent/Deploy stamped
// directly). The component tier's fake clientset is schema-blind, so the
// round-trip through a REAL apiserver is the only proof the CRD accepts the
// shape — spec.source required, templateRef optional, the nested
// prepare/agent/deploy structs validated, and the canvas-test label lands
// on the stored object (the throwaway-CR marker every consumer reads).

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/ui"
)

func TestUIWorkflowCreateSpecShapeAcceptedByRealAPIserver(t *testing.T) {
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

	// The canvas editor's declaration body: the template shape without a
	// template. Deliberately carries nested config (agent gate plugin,
	// prepare config) so the apiserver — not a fake client — validates the
	// whole structure.
	shape := `{"prepare":{"plugin":{"name":"workspace"},"config":{"repo":"example/one"}},` +
		`"agent":{"model":"mistral-small-latest","gate":{"plugin":{"name":"noop"}}},` +
		`"deploy":{"plugin":{"name":"noop"}}}`
	form := url.Values{
		"name":       {"canvas-shape-acceptance"},
		"specShape":  {shape},
		"sourceKind": {"schedule"},
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/workflows", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Harmostes-Dev-User", "writer")
	httpClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse // the 303 IS the assertion target
	}}
	res, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("POST /workflows: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /workflows = %d, want 303 — body: %s", res.StatusCode, readAll(res))
	}

	// THE point of this tier: the REAL apiserver accepted and holds the
	// object — required fields (spec.source), the nested structs, and the
	// labels all validated by the CRD, not a fake.
	wf := &v1alpha1.Workflow{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "canvas-shape-acceptance"}, wf); err != nil {
		t.Fatalf("created object not readable from the apiserver: %v", err)
	}
	if wf.Spec.TemplateRef != "" {
		t.Errorf("templateRef = %q, want empty (specShape creates are template-less)", wf.Spec.TemplateRef)
	}
	if got := wf.Spec.Prepare.Plugin.Name; got != "workspace" {
		t.Errorf("prepare plugin = %q, want workspace", got)
	}
	if got := wf.Spec.Agent.Model; got != "mistral-small-latest" {
		t.Errorf("agent model = %q, want mistral-small-latest", got)
	}
	if got := wf.Spec.Agent.Gate.Plugin.Name; got != "noop" {
		t.Errorf("agent gate plugin = %q, want noop", got)
	}
	if got := wf.Spec.Deploy.Plugin.Name; got != "noop" {
		t.Errorf("deploy plugin = %q, want noop", got)
	}
	if got := wf.Labels[v1alpha1.OwnerLabel]; got != "dev-writer" {
		t.Errorf("owner label = %q, want dev-writer", got)
	}
	if got := wf.Labels[v1alpha1.CanvasTestLabel]; got != "true" {
		t.Errorf("canvas-test label = %q, want true — the throwaway marker must survive the apiserver round-trip", got)
	}
	if !wf.Spec.Disabled {
		t.Error("canvas test CRs must land disabled (inert until enabled via the lifecycle verb)")
	}

	// Mutual exclusion through the real route: both declaration sources is
	// a 400 and stores nothing.
	form2 := url.Values{
		"name":        {"canvas-shape-both"},
		"templateRef": {"no-such-template"},
		"specShape":   {shape},
		"sourceKind":  {"schedule"},
	}
	req2, err := http.NewRequest(http.MethodPost, ts.URL+"/workflows", strings.NewReader(form2.Encode()))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req2.Header.Set("X-Harmostes-Dev-User", "writer")
	res2, err := httpClient.Do(req2)
	if err != nil {
		t.Fatalf("POST /workflows (both): %v", err)
	}
	defer func() { _ = res2.Body.Close() }()
	if res2.StatusCode != http.StatusBadRequest {
		t.Fatalf("both sources = %d, want 400", res2.StatusCode)
	}
	both := &v1alpha1.Workflow{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "canvas-shape-both"}, both); err == nil {
		t.Fatal("a rejected create must not leave an object behind")
	}
}
