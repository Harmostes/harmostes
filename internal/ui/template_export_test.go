package ui_test

// Component tier for template export (editing arc #1112, ADR-0012
// amendments 2026-12-16): Export is the SOLE UI path from a cluster-native
// template into the template repository — the 5b new-file propose machinery
// survives verbatim as its engine (same uniqueness leg, ONE tree-commit of
// creations at the per-template layout, payload whitelist + prefix, branch
// + MR), but it is no longer a creation shortcut: the route is gated on a
// SAVED cluster-native CR (404 without one, 409 for Flux-owned/unknown,
// owner isolation as on save) and renders the document from the live CR on
// the server.
//
// The GitHub happy path pins the choreography and the exact layout; the
// GitLab twin exists as the Create-action mutation probe — every commit
// action must read "create", so flipping any edit to Create:false turns
// this suite red (the GitHub tree API cannot express the action, GitLab's
// commits API spells it). The retired /templates/new/propose shortcut must
// answer 410 and never touch the forge.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	"github.com/Harmostes/harmostes/internal/ui"
	"github.com/Harmostes/harmostes/internal/ui/fixture"
)

// exportSourceRoot is the fixture source's path root — a directory-ish root
// (the deployment-sourced values tree), so the exported template lands at
// <root>/templates/<name>/template.yaml exactly as the monorepo layout has it.
const exportSourceRoot = "platform/harmostes"

func exportDocPath(name string) string {
	return exportSourceRoot + "/templates/" + name + "/template.yaml"
}

// newExportServer wires a fixture world (which seeds scratch-template, the
// cluster-native CR owned by the dev writer, plus Flux-labelled pr-review)
// against the fake GitHub forge.
func newExportServer(t *testing.T) (*httptest.Server, *fakeForge) {
	return newExportServerSeeded(t, nil)
}

// newExportServerSeeded adds routes to the fake forge's mux BEFORE the
// httptest server starts (the forge-file-taken test seeds the probe path).
func newExportServerSeeded(t *testing.T, seed func(*http.ServeMux)) (*httptest.Server, *fakeForge) {
	t.Helper()
	forge := &fakeForge{
		t:       t,
		secret:  "server-only-token",
		baseSHA: "basesha",
		blobSHA: "blobsha",
		mrURL:   "https://github.com/golden-owner/golden-repo/pull/9",
	}
	mux := forge.handler().(*http.ServeMux)
	if seed != nil {
		seed(mux)
	}
	forgeSrv := httptest.NewServer(mux)
	t.Cleanup(forgeSrv.Close)

	logger := discardLogger(t)
	srv, err := fixture.NewWorld(fixtureNamespace, logger, "../../chart")
	if err != nil {
		t.Fatalf("fixture server: %v", err)
	}
	srv.Server().SetTemplateSource(&ui.TemplateSource{
		Host: "github", Owner: "golden-owner", Repo: "golden-repo",
		BaseBranch: "main", Path: exportSourceRoot, APIBase: forgeSrv.URL,
	})
	srv.Server().SetSourceToken(forge.secret)
	ts := httptest.NewServer(srv.Server().Routes())
	t.Cleanup(ts.Close)
	return ts, forge
}

// postExport posts a JSON body (possibly empty) to the export route as the
// fixture user.
func postExport(t *testing.T, ts *httptest.Server, name, body string) (int, string) {
	t.Helper()
	if body == "" {
		body = "{}"
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/templates/"+name+"/export", strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Harmostes-Dev-User", fixture.DevUser)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST export: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestComponent_TemplateExport_HappyPath: the whole choreography against the
// fake forge — the target probe 404s (unused name), the branch is
// export- prefixed, the SAVED template's document (rendered from the CR, no
// cluster labels) lands as ONE commit of creations at the per-template
// directory layout, the MR body carries the author, and the response links
// the MR without ever leaking the token.
func TestComponent_TemplateExport_HappyPath(t *testing.T) {
	ts, forge := newExportServer(t)
	const name = "scratch-template" // the fixture world's cluster-native CR
	payloads := `{"payloadFiles":[{"path":"tasks/seed.txt","content":"seed the wiki\n","create":false}]}`
	code, body := postExport(t, ts, name, payloads)
	if code != http.StatusOK {
		t.Fatalf("export status = %d: %s", code, firstLine(body))
	}

	// Choreography order: ref(main) → branch → ref(work) → base commit →
	// two blobs (document, payload) → tree → commit → ref update → MR.
	// The uniqueness probe's 404 records nothing (the forge's default).
	want := []string{"ref", "create-branch", "ref", "get-commit", "blob", "blob", "tree", "commit", "patch-ref", "pulls"}
	if strings.Join(forge.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("forge calls = %v, want %v", forge.calls, want)
	}
	if !strings.HasPrefix(forge.branchName, "refs/heads/harmostes-ui/export-"+name+"-") {
		t.Errorf("branch ref = %q, want refs/heads/harmostes-ui/export-%s-*", forge.branchName, name)
	}

	// The tree carries BOTH paths at the per-template directory layout,
	// every entry a plain blob.
	entries, _ := forge.treeBody["tree"].([]any)
	if len(entries) != 2 {
		t.Fatalf("tree entries = %d, want 2 (document + payload, one commit)", len(entries))
	}
	paths := map[string]string{}
	for _, e := range entries {
		m, _ := e.(map[string]any)
		p, _ := m["path"].(string)
		paths[p], _ = m["sha"].(string)
		if m["mode"] != "100644" || m["type"] != "blob" {
			t.Errorf("tree entry %s: mode/type = %v/%v, want 100644/blob", p, m["mode"], m["type"])
		}
	}
	if _, ok := paths[exportDocPath(name)]; !ok {
		t.Errorf("tree lacks the template document at %s: %v", exportDocPath(name), paths)
	}
	wantPayload := exportSourceRoot + "/templates/" + name + "/tasks/seed.txt"
	if _, ok := paths[wantPayload]; !ok {
		t.Errorf("tree lacks the payload file at %s: %v", wantPayload, paths)
	}
	if got := forge.treeBody["base_tree"]; got != "treesha" {
		t.Errorf("base_tree = %v, want the base commit's tree", got)
	}

	// Blob bodies: the document rendered from the SAVED CR (identity + spec
	// only — no namespace, no cluster labels, no status), then the payload.
	if len(forge.blobBodies) != 2 {
		t.Fatalf("blobs = %d, want 2", len(forge.blobBodies))
	}
	docYAML := decodeB64(forge.blobBodies[0]["content"].(string))
	var exported struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Name      string            `json:"name"`
			Namespace string            `json:"namespace"`
			Labels    map[string]string `json:"labels"`
		} `json:"metadata"`
		Spec struct {
			Description string `json:"description"`
		} `json:"spec"`
	}
	if err := sigsyaml.Unmarshal([]byte(docYAML), &exported); err != nil {
		t.Fatalf("exported document is not valid YAML: %v\n%s", err, docYAML)
	}
	if exported.Kind != "WorkflowTemplate" || exported.APIVersion != "harmostes.dev/v1alpha1" {
		t.Errorf("exported identity = %s/%s, want WorkflowTemplate/harmostes.dev/v1alpha1", exported.APIVersion, exported.Kind)
	}
	if exported.Metadata.Name != name {
		t.Errorf("exported metadata.name = %q, want %q", exported.Metadata.Name, name)
	}
	if exported.Metadata.Namespace != "" || len(exported.Metadata.Labels) != 0 {
		t.Errorf("exported document carries cluster bookkeeping (namespace=%q labels=%v) — the repo file is identity + spec only", exported.Metadata.Namespace, exported.Metadata.Labels)
	}
	if !strings.Contains(exported.Spec.Description, "Cluster-native scratch template") {
		t.Errorf("exported spec is not the saved CR's spec: description = %q", exported.Spec.Description)
	}
	if strings.Contains(docYAML, "harmostes.dev/provenance") || strings.Contains(docYAML, "harmostes.dev/owner") {
		t.Error("exported document leaks the cluster owner/provenance labels into the repository file")
	}
	if got := decodeB64(forge.blobBodies[1]["content"].(string)); got != "seed the wiki\n" {
		t.Errorf("payload blob = %q, want the posted content", got)
	}

	// The MR: targets main, head is the new branch, body names the author
	// and the export provenance.
	if forge.prBody["base"] != "main" || forge.prBody["head"] != strings.TrimPrefix(forge.branchName, "refs/heads/") {
		t.Errorf("MR head/base = %v/%v", forge.prBody["head"], forge.prBody["base"])
	}
	if title, _ := forge.prBody["title"].(string); !strings.Contains(title, "templates: add "+name) || !strings.Contains(title, "exported from harmostes UI") {
		t.Errorf("MR title = %q, want the export title", title)
	}
	prBodyStr, _ := forge.prBody["body"].(string)
	if !strings.Contains(prBodyStr, "fixture-user") {
		t.Errorf("MR body lacks the author: %q", prBodyStr)
	}
	if !strings.Contains(prBodyStr, "exported from a cluster-native template") {
		t.Errorf("MR body lacks the export provenance: %q", prBodyStr)
	}

	// The response links the MR; the token never leaves the server.
	var out struct {
		URL    string `json:"url"`
		Branch string `json:"branch"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("response not JSON: %s", body)
	}
	if out.URL != forge.mrURL {
		t.Errorf("response url = %q, want %q", out.URL, forge.mrURL)
	}
	if strings.Contains(body, forge.secret) {
		t.Fatal("THE TOKEN LEAKED INTO THE RESPONSE — server-side credentials must never be rendered")
	}
}

// TestComponent_TemplateExport_ForgeFileTaken: the uniqueness leg — the probe
// finds the target file already on the forge and refuses before any
// mutation (the seeded route plays the existing file at the probe path).
func TestComponent_TemplateExport_ForgeFileTaken(t *testing.T) {
	const name = "scratch-template"
	ts, forge := newExportServerSeeded(t, func(mux *http.ServeMux) {
		mux.HandleFunc("GET /repos/golden-owner/golden-repo/contents/"+exportDocPath(name), func(w http.ResponseWriter, r *http.Request) {
			write(w, `{"sha":"takenblob","content":"`+encodeB64("already here")+`"}`)
		})
	})
	code, body := postExport(t, ts, name, "")
	if code != http.StatusConflict {
		t.Fatalf("taken forge file: status = %d (%s), want 409", code, firstLine(body))
	}
	for _, call := range forge.calls {
		if call == "create-branch" || call == "commit" {
			t.Fatalf("forge was mutated on a uniqueness refusal: %v", forge.calls)
		}
	}
}

// TestComponent_TemplateExport_Unconfigured: no environment source → 501, the
// absent-surface posture.
func TestComponent_TemplateExport_Unconfigured(t *testing.T) {
	logger := discardLogger(t)
	srv, err := fixture.NewWorld(fixtureNamespace, logger, "../../chart")
	if err != nil {
		t.Fatalf("fixture server: %v", err)
	}
	srv.Server().SetTemplateSource(nil)
	ts := httptest.NewServer(srv.Server().Routes())
	t.Cleanup(ts.Close)

	code, body := postExport(t, ts, "scratch-template", "")
	if code != http.StatusNotImplemented {
		t.Fatalf("unconfigured: status = %d (%s), want 501", code, firstLine(body))
	}
	if !strings.Contains(body, "No template source configured") {
		t.Errorf("refusal must name what is missing: %s", firstLine(body))
	}
}

// TestComponent_TemplateExport_ValuesModeEnv pins the mode split (#1087
// integration, kept by #1112): a VALUES-mode env source (valuesKey set —
// dev's current shape) must refuse export — a new template has no values
// entry to occupy, and landing at <values-path>/templates/<name> would be
// silent corruption. The refusal names the document-mode requirement.
func TestComponent_TemplateExport_ValuesModeEnv(t *testing.T) {
	logger := discardLogger(t)
	srv, err := fixture.NewWorld(fixtureNamespace, logger, "../../chart")
	if err != nil {
		t.Fatalf("fixture server: %v", err)
	}
	srv.Server().SetTemplateSource(&ui.TemplateSource{
		Host: "github", Owner: "Harmostes", Repo: "harmostes",
		BaseBranch: "main", Path: "chart/values.yaml", ValuesKey: "workflowTemplates",
	})
	ts := httptest.NewServer(srv.Server().Routes())
	t.Cleanup(ts.Close)

	code, body := postExport(t, ts, "scratch-template", "")
	if code != http.StatusBadRequest {
		t.Fatalf("values-mode env: status = %d (%s), want 400", code, firstLine(body))
	}
	if !strings.Contains(body, "values-mode") || !strings.Contains(body, "document-mode") {
		t.Errorf("refusal must name both modes: %s", firstLine(body))
	}
}

// TestComponent_TemplateExport_Gating: every refusal that must fire BEFORE
// any forge call — identity, saved-CR requirement (404 without a CR — the
// "export allowed without CR" mutation probe), class gate (repo-delivered
// 409 naming the owner; unmanaged 409), owner isolation (foreign = 404),
// payload whitelist.
func TestComponent_TemplateExport_Gating(t *testing.T) {
	ts, forge := newExportServer(t)

	// (a) Read-only identity: refused BEFORE anything else runs.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/templates/scratch-template/export", strings.NewReader(`{}`))
	req.Header.Set("X-Forwarded-User", "reader")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("read-only identity: status = %d, want 403", resp.StatusCode)
	}

	// (b) No such CR → 404 naming the saved-CR requirement (the export
	// promotes a SAVED template; there is nothing to promote without one).
	if code, body := postExport(t, ts, "no-such-template", ""); code != http.StatusNotFound {
		t.Errorf("no saved CR: status = %d (%s), want 404", code, firstLine(body))
	} else if !strings.Contains(body, "save the cluster-native template before exporting") {
		t.Errorf("missing-CR refusal must name the save-first gate: %s", firstLine(body))
	}

	// (c) Repo-delivered (Flux-owned pr-review) → 409 naming the class/owner.
	if code, body := postExport(t, ts, "pr-review", ""); code != http.StatusConflict {
		t.Errorf("repo-delivered export: status = %d (%s), want 409", code, firstLine(body))
	} else if !strings.Contains(body, "repo-delivered") || !strings.Contains(body, "harmostes-templates") {
		t.Errorf("repo-delivered refusal must name the class and Flux owner: %s", firstLine(body))
	}

	// (d) Foreign owner → 404 (the template belongs to someone else).
	other := map[string]string{"X-Harmostes-Dev-User": "someoneelse", "Content-Type": "application/json"}
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/templates/scratch-template/export", strings.NewReader(`{}`))
	for k, v := range other {
		req2.Header.Set(k, v)
	}
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("POST foreign: %v", err)
	}
	b2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Errorf("foreign owner: status = %d (%s), want 404", resp2.StatusCode, firstLine(string(b2)))
	}

	// (e) Payload path outside the whitelist, refused before ANY forge call.
	payloads := `{"payloadFiles":[{"path":"../escape.txt","content":"no","create":true}]}`
	if code, body := postExport(t, ts, "scratch-template", payloads); code != http.StatusBadRequest {
		t.Errorf("payload outside whitelist: status = %d (%s), want 400", code, firstLine(body))
	}

	if len(forge.calls) != 0 {
		t.Errorf("forge was touched before the gates refused: %v", forge.calls)
	}
}

// TestComponent_TemplateExport_RetiredShortcut: the 5b /templates/new/propose
// creation shortcut is RETIRED — it answers 410 Gone, names the replacement
// (Save then Export), and never touches the forge. Resurrecting it as a
// creation path turns this red.
func TestComponent_TemplateExport_RetiredShortcut(t *testing.T) {
	ts, forge := newExportServer(t)
	doc := `apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: wiki-seed
spec:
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
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/templates/new/propose",
		strings.NewReader(`{"document":`+mustQuote(doc)+`,"payloadFiles":[]}`))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Harmostes-Dev-User", fixture.DevUser)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST retired route: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("retired shortcut: status = %d (%s), want 410", resp.StatusCode, firstLine(string(b)))
	}
	body := string(b)
	if !strings.Contains(body, "retired") || !strings.Contains(body, "/export") {
		t.Errorf("410 body must name the retirement and the export route: %s", firstLine(body))
	}
	if len(forge.calls) != 0 {
		t.Errorf("the retired shortcut touched the forge: %v", forge.calls)
	}
}

// fakeGitlabForge is the GitLab twin of fakeForge — the commits API spells
// the per-file action, which is what makes the Create mutation probe
// possible (see TestComponent_TemplateExport_GitlabCreates).
type fakeGitlabForge struct {
	t          *testing.T
	secret     string
	commitBody map[string]any
	mrBody     map[string]any
	mrURL      string
	branchQ    string
}

func (f *fakeGitlabForge) handler() http.Handler {
	project := "/projects/golden-owner%2Fgolden-repo"
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+project+"/repository/branches/main", func(w http.ResponseWriter, r *http.Request) {
		f.assertAuth(r)
		write(w, `{"commit":{"id":"basesha"}}`)
	})
	mux.HandleFunc("POST "+project+"/repository/branches", func(w http.ResponseWriter, r *http.Request) {
		f.assertAuth(r)
		f.branchQ = r.URL.RawQuery
		write(w, `{}`)
	})
	mux.HandleFunc("POST "+project+"/repository/commits", func(w http.ResponseWriter, r *http.Request) {
		f.assertAuth(r)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.commitBody = body
		write(w, `{"id":"newcommitsha"}`)
	})
	mux.HandleFunc("POST "+project+"/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		f.assertAuth(r)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mrBody = body
		write(w, `{"web_url":"`+f.mrURL+`"}`)
	})
	return mux
}

func (f *fakeGitlabForge) assertAuth(r *http.Request) {
	if got := r.Header.Get("PRIVATE-TOKEN"); got != f.secret {
		f.t.Errorf("forge call %s carried PRIVATE-TOKEN %q, want the server-side token", r.URL.Path, got)
	}
}

// newGitlabExportServer wires the fixture world at the fake GitLab forge.
func newGitlabExportServer(t *testing.T) (*httptest.Server, *fakeGitlabForge) {
	t.Helper()
	forge := &fakeGitlabForge{t: t, secret: "server-only-token", mrURL: "https://gitlab.com/golden-owner/golden-repo/-/merge_requests/3"}
	forgeSrv := httptest.NewServer(forge.handler())
	t.Cleanup(forgeSrv.Close)

	logger := discardLogger(t)
	srv, err := fixture.NewWorld(fixtureNamespace, logger, "../../chart")
	if err != nil {
		t.Fatalf("fixture server: %v", err)
	}
	srv.Server().SetTemplateSource(&ui.TemplateSource{
		Host: "gitlab", Owner: "golden-owner", Repo: "golden-repo",
		BaseBranch: "main", Path: exportSourceRoot, APIBase: forgeSrv.URL,
	})
	srv.Server().SetSourceToken(forge.secret)
	ts := httptest.NewServer(srv.Server().Routes())
	t.Cleanup(ts.Close)
	return ts, forge
}

// TestComponent_TemplateExport_GitlabCreates is THE Create mutation probe: the
// commits API must carry action:"create" for the document AND the payload
// file — even when the request's own create flag says false (the export
// surface owns creation; a flip to Create:false/"update" turns this red).
func TestComponent_TemplateExport_GitlabCreates(t *testing.T) {
	ts, forge := newGitlabExportServer(t)
	const name = "scratch-template"
	// create:false on purpose — the handler must force creation regardless.
	payloads := `{"payloadFiles":[{"path":"tasks/seed.txt","content":"seed the wiki\n","create":false}]}`
	code, body := postExport(t, ts, name, payloads)
	if code != http.StatusOK {
		t.Fatalf("export status = %d: %s", code, firstLine(body))
	}

	actions, _ := forge.commitBody["actions"].([]any)
	if len(actions) != 2 {
		t.Fatalf("commit actions = %d, want 2 (document + payload)", len(actions))
	}
	wantPaths := map[string]bool{
		exportDocPath(name): false,
		exportSourceRoot + "/templates/" + name + "/tasks/seed.txt": false,
	}
	for _, a := range actions {
		m, _ := a.(map[string]any)
		p, _ := m["file_path"].(string)
		if _, ok := wantPaths[p]; !ok {
			t.Errorf("unexpected committed path %q", p)
		}
		wantPaths[p] = true
		if m["action"] != "create" {
			t.Errorf("committed %s with action %v, want \"create\" — exported files must never ride an update action", p, m["action"])
		}
	}
	for p, seen := range wantPaths {
		if !seen {
			t.Errorf("commit lacks %s: %v", p, forge.commitBody["actions"])
		}
	}
	if !strings.Contains(forge.branchQ, "branch=harmostes-ui%2Fexport-"+name+"-") {
		t.Errorf("branch query = %q, want harmostes-ui/export-%s-*", forge.branchQ, name)
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("response not JSON: %s", body)
	}
	if out.URL != forge.mrURL {
		t.Errorf("response url = %q, want %q", out.URL, forge.mrURL)
	}
}
