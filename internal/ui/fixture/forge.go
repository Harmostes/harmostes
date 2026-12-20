package fixture

// The fixture world's in-process forge (#1113): a tiny GitHub REST fake
// playing golden-owner/golden-repo — the repository the fixture pr-review
// template declares in spec.source. It exists so the e2e tier exercises the
// REAL propose/Base-Revision HTTP paths (no page.route interception): the
// server's forgeClient talks to this handler through the template source's
// APIBase, and the fixture-only seams under /__fixture/forge/* let a spec
// mutate the source between editor load and propose (the conflict scenario)
// and inspect what a proposal committed.
//
// Only the operations the UI's forge client performs are implemented: read a
// branch head, read a file / directory listing / old blob, create a branch,
// commit one file (contents PUT) or many (git data API), open a pull
// request. Branch commits never touch main — a PR does not land until a
// human merges it, and the fixture has no merge.

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"sigs.k8s.io/yaml"
)

// ForgeRepoOwner / ForgeRepoName are the coordinates the fixture template's
// spec.source names (golden-owner/golden-repo).
const (
	ForgeRepoOwner = "golden-owner"
	ForgeRepoName  = "golden-repo"
	ForgeToken     = "fixture-forge-token"
)

// Forge is the mutable fake repository.
type Forge struct {
	mu         sync.Mutex
	files      map[string]string      // path → current content on main
	blobs      map[string][]byte      // blob sha → content (kept forever: old Base Revisions stay resolvable)
	branches   map[string]string      // branch → head sha
	trees      map[string][]treeEntry // tree sha → entries
	commits    map[string]string      // commit sha → tree sha
	commitSeq  int
	mrSeq      int
	lastCommit map[string][]byte // path → content of the last branch commit
	lastMRBody string
}

type treeEntry struct {
	Path string `json:"path"`
	SHA  string `json:"sha"`
}

func blobSHAOf(content string) string {
	sum := sha1.Sum([]byte(content))
	return hex.EncodeToString(sum[:])
}

// newForge seeds the template repository: the pr-review document (rendered
// from the fixture CR so the delivered file and the live CR agree), plus
// the payload roots the drawer renders.
func newForge(document string) *Forge {
	f := &Forge{
		files:      map[string]string{},
		blobs:      map[string][]byte{},
		branches:   map[string]string{"main": "fixture0000000000000000000000000000000001"},
		trees:      map[string][]treeEntry{},
		commits:    map[string]string{},
		lastCommit: map[string][]byte{},
	}
	f.SetFile("template.yaml", document)
	f.SetFile("tasks/pr-review.txt", "Review the pull request.\n\n1. fetch the PR and its diff\n2. run the pr-review gate\n3. post the verdict\n")
	f.SetFile("plugins/pr-review", "#!/bin/sh\n# fixture pr-review gate — deterministic exit 0\nexit 0\n")
	return f
}

// SetFile mutates main's view of one path (the upstream-move seam). The
// old blob stays resolvable by its SHA — the conflict diff reads it.
func (f *Forge) SetFile(path, content string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = content
	sha := blobSHAOf(content)
	f.blobs[sha] = []byte(content)
	return sha
}

// File returns main's current content for a path.
func (f *Forge) File(path string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.files[path]
	return c, ok
}

// LastCommit returns a copy of the last branch commit's files (the e2e
// assertion seam for what a proposal actually committed).
func (f *Forge) LastCommit() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]string, len(f.lastCommit))
	for k, v := range f.lastCommit {
		out[k] = string(v)
	}
	return out
}

// Handler is the GitHub REST subset the UI's forge client speaks.
func (f *Forge) Handler() http.Handler {
	mux := http.NewServeMux()
	prefix := "/repos/" + ForgeRepoOwner + "/" + ForgeRepoName
	mux.HandleFunc("GET "+prefix+"/git/ref/heads/{branch}", f.handleBranchHead)
	mux.HandleFunc("GET "+prefix+"/contents/{path...}", f.handleGetContents)
	mux.HandleFunc("GET "+prefix+"/git/blobs/{sha}", f.handleGetBlob)
	mux.HandleFunc("POST "+prefix+"/git/refs", f.handleCreateBranch)
	mux.HandleFunc("PUT "+prefix+"/contents/{path...}", f.handlePutContents)
	mux.HandleFunc("POST "+prefix+"/git/blobs", f.handlePostBlob)
	mux.HandleFunc("GET "+prefix+"/git/commits/{sha}", f.handleGetCommit)
	mux.HandleFunc("POST "+prefix+"/git/trees", f.handlePostTree)
	mux.HandleFunc("POST "+prefix+"/git/commits", f.handlePostCommit)
	mux.HandleFunc("PATCH "+prefix+"/git/refs/heads/{branch...}", f.handlePatchRef)
	mux.HandleFunc("POST "+prefix+"/pulls", f.handlePull)
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"message":"Not Found"}`))
}

func (f *Forge) handleBranchHead(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	sha, ok := f.branches[r.PathValue("branch")]
	f.mu.Unlock()
	if !ok {
		notFound(w)
		return
	}
	writeJSON(w, map[string]any{"object": map[string]string{"sha": sha}})
}

func (f *Forge) handleGetContents(w http.ResponseWriter, r *http.Request) {
	p := r.PathValue("path")
	f.mu.Lock()
	defer f.mu.Unlock()
	if content, ok := f.files[p]; ok {
		writeJSON(w, map[string]string{
			"sha":     blobSHAOf(content),
			"content": base64.StdEncoding.EncodeToString([]byte(content)),
		})
		return
	}
	dirPrefix := strings.TrimSuffix(p, "/") + "/"
	entries := make([]map[string]string, 0)
	for path, content := range f.files {
		if !strings.HasPrefix(path, dirPrefix) {
			continue
		}
		rest := strings.TrimPrefix(path, dirPrefix)
		if strings.Contains(rest, "/") {
			continue // one level only: the contents API lists immediate children
		}
		entries = append(entries, map[string]string{
			"name": rest, "path": path, "type": "file", "sha": blobSHAOf(content),
		})
	}
	if len(entries) == 0 {
		notFound(w)
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i]["path"] < entries[j]["path"] })
	writeJSON(w, entries)
}

func (f *Forge) handleGetBlob(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	content, ok := f.blobs[r.PathValue("sha")]
	f.mu.Unlock()
	if !ok {
		notFound(w)
		return
	}
	writeJSON(w, map[string]string{
		"content":  base64.StdEncoding.EncodeToString(content),
		"encoding": "base64",
	})
}

func (f *Forge) handleCreateBranch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.branches[strings.TrimPrefix(body.Ref, "refs/heads/")] = body.SHA
	f.mu.Unlock()
	writeJSON(w, map[string]any{})
}

// handlePutContents lands the single-file proposal commit on its working
// branch: the content is recorded as the last commit (never written to main
// — the PR is not merged in the fixture).
func (f *Forge) handlePutContents(w http.ResponseWriter, r *http.Request) {
	p := r.PathValue("path")
	var body struct {
		Content string `json:"content"`
		Branch  string `json:"branch"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	content, err := base64.StdEncoding.DecodeString(body.Content)
	if err != nil {
		http.Error(w, "bad content", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.lastCommit = map[string][]byte{p: content}
	f.commitSeq++
	seq := f.commitSeq
	f.mu.Unlock()
	writeJSON(w, map[string]any{"commit": map[string]string{"sha": fmt.Sprintf("fixturecommit%030d", seq)}})
}

func (f *Forge) handlePostBlob(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	raw := []byte(body.Content)
	if body.Encoding == "base64" {
		b, err := base64.StdEncoding.DecodeString(body.Content)
		if err != nil {
			http.Error(w, "bad content", http.StatusBadRequest)
			return
		}
		raw = b
	}
	sha := blobSHAOf(string(raw))
	f.mu.Lock()
	f.blobs[sha] = raw
	f.mu.Unlock()
	writeJSON(w, map[string]string{"sha": sha})
}

func (f *Forge) handleGetCommit(w http.ResponseWriter, r *http.Request) {
	sha := r.PathValue("sha")
	f.mu.Lock()
	tree := f.commits[sha]
	f.mu.Unlock()
	if tree == "" {
		tree = "fixturetree000000000000000000000000"
	}
	writeJSON(w, map[string]any{"sha": sha, "tree": map[string]string{"sha": tree}})
}

func (f *Forge) handlePostTree(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BaseTree string      `json:"base_tree"`
		Tree     []treeEntry `json:"tree"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.commitSeq++
	seq := f.commitSeq
	treeSHA := fmt.Sprintf("fixturetree%030d", seq)
	f.trees[treeSHA] = body.Tree
	f.mu.Unlock()
	writeJSON(w, map[string]string{"sha": treeSHA})
}

func (f *Forge) handlePostCommit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Message string   `json:"message"`
		Tree    string   `json:"tree"`
		Parents []string `json:"parents"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.commitSeq++
	seq := f.commitSeq
	commitSHA := fmt.Sprintf("fixturecommit%030d", seq)
	f.commits[commitSHA] = body.Tree
	f.mu.Unlock()
	writeJSON(w, map[string]string{"sha": commitSHA})
}

// handlePatchRef fast-forwards the branch and materializes the commit's
// tree into lastCommit (the e2e assertion seam).
func (f *Forge) handlePatchRef(w http.ResponseWriter, r *http.Request) {
	branch := r.PathValue("branch")
	var body struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.branches[branch] = body.SHA
	if treeSHA := f.commits[body.SHA]; treeSHA != "" {
		landed := map[string][]byte{}
		for _, e := range f.trees[treeSHA] {
			landed[e.Path] = f.blobs[e.SHA]
		}
		f.lastCommit = landed
	}
	f.mu.Unlock()
	writeJSON(w, map[string]any{"object": map[string]string{"sha": body.SHA}})
}

func (f *Forge) handlePull(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Body string `json:"body"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.mrSeq++
	n := f.mrSeq
	f.lastMRBody = body.Body
	f.mu.Unlock()
	writeJSON(w, map[string]string{
		"html_url": fmt.Sprintf("https://github.com/%s/%s/pull/%d", ForgeRepoOwner, ForgeRepoName, n),
	})
}

// templateDocumentYAML renders the fixture pr-review CR as the repo document
// the template would live as (identity + spec, no cluster bookkeeping) — the
// fixture forge's template.yaml.
func templateDocumentYAML(t *v1alpha1.WorkflowTemplate) string {
	doc := struct {
		APIVersion string                        `json:"apiVersion"`
		Kind       string                        `json:"kind"`
		Metadata   map[string]string             `json:"metadata"`
		Spec       v1alpha1.WorkflowTemplateSpec `json:"spec"`
	}{
		APIVersion: v1alpha1.SchemeGroupVersion.Identifier(),
		Kind:       "WorkflowTemplate",
		Metadata:   map[string]string{"name": t.Name},
		Spec:       t.Spec,
	}
	b, err := yaml.Marshal(doc)
	if err != nil {
		return "# fixture document render failed: " + err.Error()
	}
	return string(b)
}

// handleFixture serves the fixture-only test seams (mounted by World.Routes):
//
//	POST /__fixture/forge/file  {"path":"...","content":"..."}  mutate main's file (an upstream move)
//	GET  /__fixture/forge/file?path=...                        read main's file + blob sha
//	GET  /__fixture/forge/last-commit                          the files the last branch commit landed
func (w *World) handleFixture(rw http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/__fixture/forge/file":
		var body struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Path == "" {
			http.Error(rw, "bad request", http.StatusBadRequest)
			return true
		}
		sha := w.forge.SetFile(body.Path, body.Content)
		writeJSON(rw, map[string]string{"path": body.Path, "sha": sha})
		return true
	case r.Method == http.MethodGet && r.URL.Path == "/__fixture/forge/file":
		content, ok := w.forge.File(r.URL.Query().Get("path"))
		if !ok {
			http.Error(rw, "not found", http.StatusNotFound)
			return true
		}
		writeJSON(rw, map[string]string{"content": content, "sha": blobSHAOf(content)})
		return true
	case r.Method == http.MethodGet && r.URL.Path == "/__fixture/forge/last-commit":
		writeJSON(rw, map[string]any{"files": w.forge.LastCommit()})
		return true
	}
	return false
}
