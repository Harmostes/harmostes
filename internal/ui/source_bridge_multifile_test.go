package ui_test

// Component tier for the multi-file commit (#1077 slice 3c): payload file
// edits ride the template proposal as ONE tree-commit on the working
// branch — never N sequential contents-PUTs (N commits, shredded review
// diff) — and every payload path passes the whitelist before any forge
// mutation. The single-file flow (empty payloadFiles) stays byte-identical.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Harmostes/harmostes/internal/ui/fixture"
)

// postProposeWithPayloads posts the document plus a raw payloadFiles JSON
// array to the propose route as the fixture user.
func postProposeWithPayloads(t *testing.T, ts *httptest.Server, name, document, payloadFiles string) (int, string) {
	t.Helper()
	return postProposeBody(t, ts, name, proposeBody(t, document, payloadFiles))
}

// postProposeBody posts a raw JSON body to the propose route as the fixture
// user (the payload drawer's edits travel beside the document).
func postProposeBody(t *testing.T, ts *httptest.Server, name, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/templates/"+name+"/propose", strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Harmostes-Dev-User", fixture.DevUser)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST propose: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// proposeBody builds the propose JSON: the document, optionally with a raw
// payloadFiles array.
func proposeBody(t *testing.T, document, payloadFiles string) string {
	t.Helper()
	b := `{"document":` + mustQuote(document)
	if payloadFiles != "" {
		b += `,"payloadFiles":` + payloadFiles
	}
	return b + `}`
}

// TestComponent_Propose_MultifileOneCommit: one payload file + the document
// land as ONE commit — the tree carries BOTH paths, exactly one commit
// exists, the ref fast-forwards.
func TestComponent_Propose_MultifileOneCommit(t *testing.T) {
	ts, forge := newProposeServer(t)
	// The payload edit carries its Base Revision (#1113): the fake forge's
	// tasks/pr-review.txt blob sha is "fileblob" — an update whose base
	// matches is conflict-free.
	payloads := `[{"path":"tasks/pr-review.txt","content":"fetch the PR\nreview the diff\nverdict: ship it\n","create":false,"baseSha":"fileblob"}]`
	code, body := postProposeWithPayloads(t, ts, "pr-review", editedDocument, payloads)
	if code != http.StatusOK {
		t.Fatalf("propose status = %d: %s", code, firstLine(body))
	}

	// ONE commit: ref(main) → contents → branch → ref(work) → base commit
	// → two blobs → tree → commit → ref update → MR. Never a second
	// put-contents/commit round.
	want := []string{"ref", "get-contents", "create-branch", "ref", "get-commit", "blob", "blob", "tree", "commit", "patch-ref", "pulls"}
	if strings.Join(forge.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("forge calls = %v, want %v", forge.calls, want)
	}

	// The single tree carries BOTH paths, every entry a plain blob.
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
	if _, ok := paths["template.yaml"]; !ok {
		t.Errorf("tree lacks the template document: %v", paths)
	}
	if _, ok := paths["tasks/pr-review.txt"]; !ok {
		t.Errorf("tree lacks the payload file: %v", paths)
	}
	if got := forge.treeBody["base_tree"]; got != "treesha" {
		t.Errorf("base_tree = %v, want the base commit's tree", got)
	}

	// Blob bodies: base64 encoding, document splice then payload content.
	if len(forge.blobBodies) != 2 {
		t.Fatalf("blobs = %d, want 2", len(forge.blobBodies))
	}
	if got := forge.blobBodies[0]["encoding"]; got != "base64" {
		t.Errorf("blob encoding = %v, want base64", got)
	}
	docContent := decodeB64(forge.blobBodies[0]["content"].(string))
	if !strings.Contains(docContent, "llama3:8b") || !strings.Contains(docContent, "reviewReady:") {
		t.Errorf("blob 0 is not the spliced document: %.80s", docContent)
	}
	payloadContent := decodeB64(forge.blobBodies[1]["content"].(string))
	if payloadContent != "fetch the PR\nreview the diff\nverdict: ship it\n" {
		t.Errorf("blob 1 is not the payload content: %q", payloadContent)
	}

	// The commit anchors on the base head and fast-forwards the branch —
	// force stays off (a non-fast-forward must fail at the forge).
	parents, _ := forge.gitCommitBody["parents"].([]any)
	if len(parents) != 1 || parents[0] != "basesha" {
		t.Errorf("commit parents = %v, want [basesha]", parents)
	}
	if forge.gitCommitBody["tree"] != "newtreesha" {
		t.Errorf("commit tree = %v, want the new tree", forge.gitCommitBody["tree"])
	}
	if sha, _ := forge.patchRefBody["sha"].(string); sha != "newcommitsha" {
		t.Errorf("patch-ref sha = %v, want newcommitsha", forge.patchRefBody["sha"])
	}
	if force, ok := forge.patchRefBody["force"].(bool); !ok || force {
		t.Errorf("patch-ref force = %v, want false (fast-forward only)", forge.patchRefBody["force"])
	}
	if forge.patchRefBranch != strings.TrimPrefix(forge.branchName, "refs/heads/") {
		t.Errorf("patched ref %q != created branch %q", forge.patchRefBranch, forge.branchName)
	}
	if !strings.HasPrefix(forge.patchRefBranch, "harmostes-ui/pr-review-") {
		t.Errorf("patched ref branch = %q, want harmostes-ui/pr-review-*", forge.patchRefBranch)
	}
}

// TestComponent_Propose_PayloadPathRefused: a traversal path is refused at
// the door — 400 naming the offending path, and not ONE route touched on
// the forge (no read, no branch, no commit, no MR).
func TestComponent_Propose_PayloadPathRefused(t *testing.T) {
	ts, forge := newProposeServer(t)
	payloads := `[{"path":"../secrets","content":"this never leaves the console","create":true}]`
	code, body := postProposeWithPayloads(t, ts, "pr-review", editedDocument, payloads)
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d (%s), want 400", code, firstLine(body))
	}
	if !strings.Contains(body, "../secrets") {
		t.Errorf("refusal must name the offending path: %s", body)
	}
	if len(forge.calls) != 0 {
		t.Errorf("forge calls = %v, want none — a refused proposal must not mutate anything", forge.calls)
	}
}

// TestComponent_Propose_EmptyPayloads_SingleFileFlow: an explicitly empty
// payloadFiles array keeps the byte-identical single-file flow — contents
// PUT with the blob-sha fast-forward guard, no git-data routes at all.
func TestComponent_Propose_EmptyPayloads_SingleFileFlow(t *testing.T) {
	ts, forge := newProposeServer(t)
	code, body := postProposeWithPayloads(t, ts, "pr-review", editedDocument, `[]`)
	if code != http.StatusOK {
		t.Fatalf("propose status = %d: %s", code, firstLine(body))
	}
	want := []string{"ref", "get-contents", "create-branch", "put-contents", "pulls"}
	if strings.Join(forge.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("forge calls = %v, want %v", forge.calls, want)
	}
	if forge.commitBody["sha"] != "blobsha" {
		t.Error("single-file commit lost the fast-forward blob sha")
	}
}
