package ui_test

// Component tier for new-file template authoring (canvas slice 5b, #1087):
// the new route proposes a brand-new template document to the environment's
// template source. The GitHub happy path pins the choreography (uniqueness
// probe 404 → branch → ONE tree-commit of creations → MR) and the exact
// file layout; the GitLab twin exists as the Create-action mutation probe —
// every commit action must read "create", so flipping any edit to
// Create:false turns this suite red (the GitHub tree API cannot express the
// action, GitLab's commits API spells it).

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Harmostes/harmostes/internal/ui"
	"github.com/Harmostes/harmostes/internal/ui/fixture"
)

// newFileSourceRoot is the fixture source's path root — a directory-ish
// root (the deployment-sourced values tree), so the new template lands at
// <root>/templates/<name>/template.yaml exactly as the monorepo layout has it.
const newFileSourceRoot = "platform/harmostes"

func newFileDocPath(name string) string {
	return newFileSourceRoot + "/templates/" + name + "/template.yaml"
}

// newFileSkeletonDocument is a minimal valid new-template document (the
// same shape skeletonTemplateDocument renders, restated here because the
// component tier cannot reach unexported ui internals).
const newFileSkeletonDocument = `apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: %s
spec:
  description: Fresh template authored in the UI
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

// newNewFileServer is newProposeServer's wiring with a DIRECTORY-pathed
// source root (new-file proposals land under the root's templates/ tree,
// not at the values file itself).
func newNewFileServer(t *testing.T) (*httptest.Server, *fakeForge) {
	return newNewFileServerSeeded(t, nil)
}

// newNewFileServerSeeded adds routes to the fake forge's mux BEFORE the
// httptest server starts (the forge-file-taken test seeds the probe path).
func newNewFileServerSeeded(t *testing.T, seed func(*http.ServeMux)) (*httptest.Server, *fakeForge) {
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
		BaseBranch: "main", Path: newFileSourceRoot, APIBase: forgeSrv.URL,
	})
	srv.Server().SetSourceToken(forge.secret)
	ts := httptest.NewServer(srv.Server().Routes())
	t.Cleanup(ts.Close)
	return ts, forge
}

// postNewFile posts a raw JSON body to the new-file route as the fixture
// user. A 200 also proves the ROUTE: the literal /templates/new/propose
// beats /templates/{name}/propose — the old handler would 502 reading a
// values file that never exists at the source root.
func postNewFile(t *testing.T, ts *httptest.Server, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/templates/new/propose", strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Harmostes-Dev-User", fixture.DevUser)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST new-file propose: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// newFileBody builds the new-file JSON: the document plus an optional raw
// payloadFiles array.
func newFileBody(t *testing.T, document, payloadFiles string) string {
	t.Helper()
	b := `{"document":` + mustQuote(document)
	if payloadFiles != "" {
		b += `,"payloadFiles":` + payloadFiles
	}
	return b + `}`
}

// TestComponent_NewFile_Propose_HappyPath: the whole choreography against the
// fake forge — the probe 404s (name unused), the branch is new- prefixed,
// the document and the payload file land as ONE commit of creations at the
// per-template directory layout, the MR body carries the author, and the
// response links the MR without ever leaking the token.
func TestComponent_NewFile_Propose_HappyPath(t *testing.T) {
	ts, forge := newNewFileServer(t)
	const name = "wiki-seed"
	doc := fmt.Sprintf(newFileSkeletonDocument, name)
	payloads := `[{"path":"tasks/seed.txt","content":"seed the wiki\n","create":false}]`
	code, body := postNewFile(t, ts, newFileBody(t, doc, payloads))
	if code != http.StatusOK {
		t.Fatalf("new-file propose status = %d: %s", code, firstLine(body))
	}

	// Choreography order: ref(main) → branch → ref(work) → base commit →
	// two blobs (document, payload) → tree → commit → ref update → MR.
	// The uniqueness probe's 404 records nothing (the forge's default).
	want := []string{"ref", "create-branch", "ref", "get-commit", "blob", "blob", "tree", "commit", "patch-ref", "pulls"}
	if strings.Join(forge.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("forge calls = %v, want %v", forge.calls, want)
	}
	if !strings.HasPrefix(forge.branchName, "refs/heads/harmostes-ui/new-"+name+"-") {
		t.Errorf("branch ref = %q, want refs/heads/harmostes-ui/new-%s-*", forge.branchName, name)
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
	if _, ok := paths[newFileDocPath(name)]; !ok {
		t.Errorf("tree lacks the template document at %s: %v", newFileDocPath(name), paths)
	}
	wantPayload := newFileSourceRoot + "/templates/" + name + "/tasks/seed.txt"
	if _, ok := paths[wantPayload]; !ok {
		t.Errorf("tree lacks the payload file at %s: %v", wantPayload, paths)
	}
	if got := forge.treeBody["base_tree"]; got != "treesha" {
		t.Errorf("base_tree = %v, want the base commit's tree", got)
	}

	// Blob bodies: the document VERBATIM (a new file has no splice base),
	// then the payload content.
	if len(forge.blobBodies) != 2 {
		t.Fatalf("blobs = %d, want 2", len(forge.blobBodies))
	}
	if got := decodeB64(forge.blobBodies[0]["content"].(string)); got != doc {
		t.Errorf("document blob is not the posted document verbatim:\n%s", got)
	}
	if got := decodeB64(forge.blobBodies[1]["content"].(string)); got != "seed the wiki\n" {
		t.Errorf("payload blob = %q, want the posted content", got)
	}

	// The MR: targets main, head is the new branch, body names the author.
	if forge.prBody["base"] != "main" || forge.prBody["head"] != strings.TrimPrefix(forge.branchName, "refs/heads/") {
		t.Errorf("MR head/base = %v/%v", forge.prBody["head"], forge.prBody["base"])
	}
	prBodyStr, _ := forge.prBody["body"].(string)
	if !strings.Contains(prBodyStr, "fixture-user") {
		t.Errorf("MR body lacks the author: %q", prBodyStr)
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

// TestComponent_NewFile_Propose_ClusterNameTaken: uniqueness leg (a) — a name
// the fixture namespace already carries is refused before ANY forge call.
func TestComponent_NewFile_Propose_ClusterNameTaken(t *testing.T) {
	ts, forge := newNewFileServer(t)
	doc := fmt.Sprintf(newFileSkeletonDocument, "pr-review") // the fixture world's live CR
	code, body := postNewFile(t, ts, newFileBody(t, doc, ""))
	if code != http.StatusConflict {
		t.Fatalf("taken cluster name: status = %d (%s), want 409", code, firstLine(body))
	}
	if len(forge.calls) != 0 {
		t.Errorf("forge was touched on a cluster-uniqueness refusal: %v", forge.calls)
	}
}

// TestComponent_NewFile_Propose_ForgeFileTaken: uniqueness leg (b) — the probe
// finds the target file already on the forge and refuses before any
// mutation (the seeded route plays the existing file at the probe path).
func TestComponent_NewFile_Propose_ForgeFileTaken(t *testing.T) {
	const name = "wiki-lint"
	ts, forge := newNewFileServerSeeded(t, func(mux *http.ServeMux) {
		mux.HandleFunc("GET /repos/golden-owner/golden-repo/contents/"+newFileDocPath(name), func(w http.ResponseWriter, r *http.Request) {
			write(w, `{"sha":"takenblob","content":"`+encodeB64("already here")+`"}`)
		})
	})
	doc := fmt.Sprintf(newFileSkeletonDocument, name)
	code, body := postNewFile(t, ts, newFileBody(t, doc, ""))
	if code != http.StatusConflict {
		t.Fatalf("taken forge file: status = %d (%s), want 409", code, firstLine(body))
	}
	for _, call := range forge.calls {
		if call == "create-branch" || call == "commit" {
			t.Fatalf("forge was mutated on a uniqueness refusal: %v", forge.calls)
		}
	}
}

// TestComponent_NewFile_Propose_Unconfigured: no environment source → 501, the
// absent-surface posture (a new template has no CR to fall back through).
func TestComponent_NewFile_Propose_Unconfigured(t *testing.T) {
	logger := discardLogger(t)
	srv, err := fixture.NewWorld(fixtureNamespace, logger, "../../chart")
	if err != nil {
		t.Fatalf("fixture server: %v", err)
	}
	srv.Server().SetTemplateSource(nil)
	ts := httptest.NewServer(srv.Server().Routes())
	t.Cleanup(ts.Close)

	code, body := postNewFile(t, ts, newFileBody(t, fmt.Sprintf(newFileSkeletonDocument, "fresh"), ""))
	if code != http.StatusNotImplemented {
		t.Fatalf("unconfigured: status = %d (%s), want 501", code, firstLine(body))
	}
	if !strings.Contains(body, "No template source configured") {
		t.Errorf("refusal must name what is missing: %s", firstLine(body))
	}
}

// TestComponent_NewFile_Propose_ValuesModeEnv pins the mode split (#1087
// integration): a VALUES-mode env source (valuesKey set — dev's current
// shape) must refuse new-file authoring — a new template has no values
// entry to occupy, and landing at <values-path>/templates/<name> would be
// silent corruption. The refusal names the document-mode requirement.
func TestComponent_NewFile_Propose_ValuesModeEnv(t *testing.T) {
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

	code, body := postNewFile(t, ts, newFileBody(t, fmt.Sprintf(newFileSkeletonDocument, "fresh"), ""))
	if code != http.StatusBadRequest {
		t.Fatalf("values-mode env: status = %d (%s), want 400", code, firstLine(body))
	}
	if !strings.Contains(body, "values-mode") || !strings.Contains(body, "document-mode") {
		t.Errorf("refusal must name both modes: %s", firstLine(body))
	}
}

// TestComponent_NewFile_Propose_Rejections: the guard chain in order — identity,
// payload whitelist (before any forge call), YAML, kind, self-naming, DNS
// name, length.
func TestComponent_NewFile_Propose_Rejections(t *testing.T) {
	ts, forge := newNewFileServer(t)

	// Read-only identity: rejected BEFORE anything else runs.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/templates/new/propose",
		strings.NewReader(`{"document":"kind: WorkflowTemplate"}`))
	req.Header.Set("X-Forwarded-User", "reader")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("read-only identity: status = %d, want 403", resp.StatusCode)
	}

	// Broken YAML.
	if code, _ := postNewFile(t, ts, newFileBody(t, "not: [valid", "")); code != http.StatusBadRequest {
		t.Errorf("broken YAML: status = %d, want 400", code)
	}
	// Wrong kind.
	if code, _ := postNewFile(t, ts, newFileBody(t, "apiVersion: harmostes.dev/v1alpha1\nkind: Workflow\nmetadata:\n  name: fresh\n", "")); code != http.StatusBadRequest {
		t.Errorf("wrong kind: status = %d, want 400", code)
	}
	// Empty name — there is no page to take the name from.
	if code, _ := postNewFile(t, ts, newFileBody(t, "apiVersion: harmostes.dev/v1alpha1\nkind: WorkflowTemplate\nspec: {}\n", "")); code != http.StatusBadRequest {
		t.Errorf("missing name: status = %d, want 400", code)
	}
	// Non-DNS names (regex + length guards, same rule workflows obey).
	long := strings.Repeat("a", 64)
	for _, bad := range []string{"Bad_Name", "-lead", "fresh template", long} {
		doc := fmt.Sprintf(newFileSkeletonDocument, bad)
		if code, _ := postNewFile(t, ts, newFileBody(t, doc, "")); code != http.StatusBadRequest {
			t.Errorf("invalid name %q: status = %d, want 400", bad, code)
		}
	}
	// A payload path outside the whitelist, refused before ANY forge call.
	payloads := `[{"path":"../escape.txt","content":"no","create":true}]`
	doc := fmt.Sprintf(newFileSkeletonDocument, "fresh")
	if code, body := postNewFile(t, ts, newFileBody(t, doc, payloads)); code != http.StatusBadRequest {
		t.Errorf("payload outside whitelist: status = %d (%s), want 400", code, firstLine(body))
	}
	if len(forge.calls) != 0 {
		t.Errorf("forge was touched before the whitelist refused: %v", forge.calls)
	}
}

// fakeGitlabForge is the GitLab twin of fakeForge — the commits API spells
// the per-file action, which is what makes the Create mutation probe
// possible (see TestComponent_NewFile_Propose_GitlabCreates).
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

// newGitlabNewFileServer wires the fixture world at the fake GitLab forge.
func newGitlabNewFileServer(t *testing.T) (*httptest.Server, *fakeGitlabForge) {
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
		BaseBranch: "main", Path: newFileSourceRoot, APIBase: forgeSrv.URL,
	})
	srv.Server().SetSourceToken(forge.secret)
	ts := httptest.NewServer(srv.Server().Routes())
	t.Cleanup(ts.Close)
	return ts, forge
}

// TestComponent_NewFile_Propose_GitlabCreates is THE Create mutation probe: the
// commits API must carry action:"create" for the document AND the payload
// file — even when the request's own create flag says false (the new-file
// surface owns creation; a flip to Create:false/"update" turns this red).
func TestComponent_NewFile_Propose_GitlabCreates(t *testing.T) {
	ts, forge := newGitlabNewFileServer(t)
	const name = "wiki-seed"
	doc := fmt.Sprintf(newFileSkeletonDocument, name)
	// create:false on purpose — the handler must force creation regardless.
	payloads := `[{"path":"tasks/seed.txt","content":"seed the wiki\n","create":false}]`
	code, body := postNewFile(t, ts, newFileBody(t, doc, payloads))
	if code != http.StatusOK {
		t.Fatalf("new-file propose status = %d: %s", code, firstLine(body))
	}

	actions, _ := forge.commitBody["actions"].([]any)
	if len(actions) != 2 {
		t.Fatalf("commit actions = %d, want 2 (document + payload)", len(actions))
	}
	wantPaths := map[string]bool{
		newFileDocPath(name): false,
		newFileSourceRoot + "/templates/" + name + "/tasks/seed.txt": false,
	}
	for _, a := range actions {
		m, _ := a.(map[string]any)
		p, _ := m["file_path"].(string)
		if _, ok := wantPaths[p]; !ok {
			t.Errorf("unexpected committed path %q", p)
		}
		wantPaths[p] = true
		if m["action"] != "create" {
			t.Errorf("committed %s with action %v, want \"create\" — new files must never ride an update action", p, m["action"])
		}
	}
	for p, seen := range wantPaths {
		if !seen {
			t.Errorf("commit lacks %s: %v", p, forge.commitBody["actions"])
		}
	}
	if !strings.Contains(forge.branchQ, "branch=harmostes-ui%2Fnew-"+name+"-") {
		t.Errorf("branch query = %q, want harmostes-ui/new-%s-*", forge.branchQ, name)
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
