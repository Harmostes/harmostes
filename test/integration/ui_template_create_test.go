//go:build integration

package integration

// The editing-arc slice 2 acceptance (#1112): cluster-native template
// creation against a REAL apiserver — the CRD schema validates the nested
// spec the fake clientset is blind to, and the server-owned labels land
// (owner from the authenticated identity, provenance ui-authored; the
// document's own metadata never rides through).
//
// It also proves the export route's forge-missing behavior: a getFile 404
// (the target path is absent) lets the export proceed to branch+commit+MR,
// while a transport failure (non-404) refuses with 502 before any branch is
// created — a dead forge must never read as an unused name.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/ui"
)

func TestUITemplateCreateAcceptedByRealAPIserver(t *testing.T) {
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

	// Deliberately nested spec (timeout, maxFixes, scope, source) so the
	// real apiserver validates the whole structure; the document's own
	// namespace/labels are spoofed and must be ignored.
	doc := `apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: real-create
  namespace: ignored-ns
  labels:
    harmostes.dev/owner: spoofed
    harmostes.dev/provenance: tampered
spec:
  description: created against a real apiserver
  prepare:
    plugin:
      name: workspace
      timeout: 5m
  agent:
    model: test-model
    maxFixes: 3
    gate:
      plugin:
        name: noop
  deploy:
    plugin:
      name: noop
  scope:
    - name: label
      kind: string
      label: Label trigger
      default: needs-review
  source:
    forge: github
    repo: Harmostes/templates
    path: templates/real-create/template.yaml
`
	body, _ := json.Marshal(map[string]string{"document": doc})
	post := func() *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/templates/new", strings.NewReader(string(body)))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Harmostes-Dev-User", "writer")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /templates/new: %v", err)
		}
		return res
	}

	res := post()
	respBody := readAll(res)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("create = %d, want 200 — body: %s", res.StatusCode, respBody)
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(respBody), &out); err != nil {
		t.Fatalf("create response not JSON: %s", respBody)
	}
	if out["redirect"] != "/templates/real-create" {
		t.Errorf("redirect = %q, want /templates/real-create", out["redirect"])
	}

	// THE point of this tier: the REAL apiserver accepted and holds the
	// object — nested structs validated by the CRD schema.
	var stored v1alpha1.WorkflowTemplate
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "real-create"}, &stored); err != nil {
		t.Fatalf("created template not readable from the apiserver: %v", err)
	}
	if stored.Namespace != "default" {
		t.Errorf("stored namespace = %q, want the server's namespace (the document's namespace is ignored)", stored.Namespace)
	}
	if got := stored.Labels[v1alpha1.OwnerLabel]; got != ui.DevOwnerPrefix+"writer" {
		t.Errorf("owner label = %q, want %q", got, ui.DevOwnerPrefix+"writer")
	}
	if got := stored.Labels[v1alpha1.ProvenanceLabel]; got != v1alpha1.ProvenanceUI {
		t.Errorf("provenance label = %q, want %q", got, v1alpha1.ProvenanceUI)
	}
	if len(stored.Labels) != 2 {
		t.Errorf("labels = %v, want exactly owner+provenance (the document's labels must not leak)", stored.Labels)
	}
	if stored.Spec.Description != "created against a real apiserver" {
		t.Errorf("description = %q", stored.Spec.Description)
	}
	if stored.Spec.Prepare.Plugin.Timeout != "5m" {
		t.Errorf("prepare.plugin.timeout = %q, want 5m", stored.Spec.Prepare.Plugin.Timeout)
	}
	if stored.Spec.Agent.MaxFixes != 3 || stored.Spec.Agent.Model != "test-model" {
		t.Errorf("agent fields lost: maxFixes=%d model=%q", stored.Spec.Agent.MaxFixes, stored.Spec.Agent.Model)
	}
	if len(stored.Spec.Scope) != 1 || stored.Spec.Scope[0].Name != "label" {
		t.Errorf("scope = %+v, want the label entry", stored.Spec.Scope)
	}
	if stored.Spec.Source == nil || stored.Spec.Source.Path != "templates/real-create/template.yaml" {
		t.Errorf("source = %+v, want the document's declared source", stored.Spec.Source)
	}

	// A duplicate create is a 409 on the real apiserver (AlreadyExists).
	res2 := post()
	body2 := readAll(res2)
	_ = res2.Body.Close()
	if res2.StatusCode != http.StatusConflict {
		t.Errorf("duplicate create = %d, want 409 — body: %s", res2.StatusCode, body2)
	}
}

// TestUITemplateExportForgeMissingAgainstRealAPIserver pins the export
// route's forge-missing split against the real apiserver: the target probe
// 404 (absent file) lets the export proceed to branch+commit+MR; a
// transport failure (500) refuses with 502 and creates no branch.
func TestUITemplateExportForgeMissingAgainstRealAPIserver(t *testing.T) {
	c := startEnv(t)
	ctx := context.Background()

	var (
		mu          sync.Mutex
		probeStatus = 404
		branches    int
		paths       []string
		committed   []string
		prOpened    bool
	)
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/contents/"):
			if probeStatus == 404 {
				http.NotFound(w, r)
				return
			}
			http.Error(w, "forge down", http.StatusInternalServerError)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/git/ref/heads/main"):
			_, _ = io.WriteString(w, `{"object":{"sha":"basesha"}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/refs"):
			branches++
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/git/ref/heads/"):
			_, _ = io.WriteString(w, `{"object":{"sha":"basesha"}}`)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/git/commits/"):
			_, _ = io.WriteString(w, `{"sha":"basesha","tree":{"sha":"treesha"}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/blobs"):
			var req struct {
				Content  string `json:"content"`
				Encoding string `json:"encoding"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if raw, err := base64.StdEncoding.DecodeString(req.Content); err == nil {
				committed = append(committed, string(raw))
			}
			_, _ = io.WriteString(w, `{"sha":"blobsha"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/trees"):
			var req struct {
				Tree []struct {
					Path string `json:"path"`
				} `json:"tree"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			for _, e := range req.Tree {
				paths = append(paths, e.Path)
			}
			_, _ = io.WriteString(w, `{"sha":"newtreesha"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/commits"):
			_, _ = io.WriteString(w, `{"sha":"newcommitsha"}`)
		case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/git/refs/heads/"):
			_, _ = io.WriteString(w, `{"object":{"sha":"newcommitsha"}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			prOpened = true
			_, _ = io.WriteString(w, `{"html_url":"https://example.test/pr/1"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer forge.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := ui.New(c, "default", logger, nil, nil)
	if err != nil {
		t.Fatalf("ui server: %v", err)
	}
	s.SetDevWriteEnabled(true)
	s.SetTemplateSource(&ui.TemplateSource{
		Host: "github", Owner: "golden-owner", Repo: "golden-repo",
		BaseBranch: "main", Path: "templates-root", APIBase: forge.URL,
	})
	s.SetSourceToken("server-only-token")
	ts := httptest.NewServer(s.Routes())
	defer ts.Close()

	// A saved cluster-native template (created through the real create
	// route) — export is gated on a saved CR.
	doc := `apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: export-real
spec:
  description: export against the real apiserver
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
	createBody, _ := json.Marshal(map[string]string{"document": doc})
	creq, _ := http.NewRequest(http.MethodPost, ts.URL+"/templates/new", strings.NewReader(string(createBody)))
	creq.Header.Set("Content-Type", "application/json")
	creq.Header.Set("X-Harmostes-Dev-User", "writer")
	cres, err := http.DefaultClient.Do(creq)
	if err != nil {
		t.Fatalf("POST create: %v", err)
	}
	cbody := readAll(cres)
	_ = cres.Body.Close()
	if cres.StatusCode != http.StatusOK {
		t.Fatalf("seed create = %d, want 200 — body: %s", cres.StatusCode, cbody)
	}
	var seed v1alpha1.WorkflowTemplate
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "export-real"}, &seed); err != nil {
		t.Fatalf("seeded CR not readable: %v", err)
	}

	postExport := func(name string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/templates/"+name+"/export", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Harmostes-Dev-User", "writer")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST export: %v", err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}

	// (1) Target absent (probe 404) → the export proceeds: one branch, the
	// document at the per-template layout, one MR.
	code, body := postExport("export-real")
	if code != http.StatusOK {
		t.Fatalf("export (absent target) = %d, want 200 — body: %s", code, body)
	}
	mu.Lock()
	gotBranches, gotPaths, gotCommitted, gotPR := branches, append([]string(nil), paths...), append([]string(nil), committed...), prOpened
	mu.Unlock()
	if gotBranches != 1 || !gotPR {
		t.Errorf("export choreography: branches=%d prOpened=%v, want 1/true", gotBranches, gotPR)
	}
	wantPath := "templates-root/templates/export-real/template.yaml"
	found := false
	for _, p := range gotPaths {
		if p == wantPath {
			found = true
		}
	}
	if !found {
		t.Errorf("committed paths = %v, want %q", gotPaths, wantPath)
	}
	if len(gotCommitted) != 1 || !strings.Contains(gotCommitted[0], "name: export-real") {
		t.Errorf("committed document = %v, want the saved CR's canonical document", gotCommitted)
	}
	if len(gotCommitted) == 1 && (strings.Contains(gotCommitted[0], "namespace:") || strings.Contains(gotCommitted[0], "provenance")) {
		t.Errorf("exported document leaked cluster bookkeeping:\n%s", gotCommitted[0])
	}

	// (2) Transport failure on the probe (500): refuses with 502 BEFORE any
	// branch — a dead forge must never read as an unused name.
	mu.Lock()
	probeStatus = 500
	mu.Unlock()
	code2, body2 := postExport("export-real")
	if code2 != http.StatusBadGateway {
		t.Errorf("export (dead forge) = %d, want 502 — body: %s", code2, body2)
	}
	mu.Lock()
	afterBranches := branches
	mu.Unlock()
	if afterBranches != 1 {
		t.Errorf("a dead forge still created a branch (branches=%d, want 1)", afterBranches)
	}

	// (3) A template with no saved CR → 404 (export is gated on the CR).
	code3, body3 := postExport("no-such-template")
	if code3 != http.StatusNotFound {
		t.Errorf("export (no CR) = %d, want 404 — body: %s", code3, body3)
	}
}
