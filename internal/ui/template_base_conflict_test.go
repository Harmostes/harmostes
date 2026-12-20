package ui_test

// Component tier for the Base Revision conflict contract (#1113, ADR-0012
// amendments 2026-12-16): the editor records the forge blob SHAs of the
// files it renders (GET /templates/{name}/source-base); propose carries
// them; a file moved since is a 409 naming the stale files per-file with the
// structured current-vs-base diff; Re-apply splices the user's path-
// addressed edits onto the new file (untouched upstream changes survive),
// Force applies the whole document anyway; a conflict in any file fails the
// WHOLE propose (no partial commits). The no-conflict path stays
// byte-identical to the pre-#1113 engine.

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Harmostes/harmostes/internal/ui/fixture"
)

type conflictFileJSON struct {
	Path       string `json:"path"`
	Status     string `json:"status"`
	BaseSHA    string `json:"baseSha"`
	CurrentSHA string `json:"currentSha"`
	Diff       []struct {
		Kind string `json:"kind"`
		Text string `json:"text"`
	} `json:"diff"`
}

type conflictBodyJSON struct {
	Conflict bool               `json:"conflict"`
	Message  string             `json:"message"`
	Files    []conflictFileJSON `json:"files"`
}

func parseConflict(t *testing.T, body string) conflictBodyJSON {
	t.Helper()
	var out conflictBodyJSON
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("409 body is not the conflict JSON: %v\n%s", err, body)
	}
	return out
}

func hasCall(calls []string, want string) bool {
	for _, c := range calls {
		if c == want {
			return true
		}
	}
	return false
}

func assertNoForgeMutation(t *testing.T, forge *fakeForge) {
	t.Helper()
	for _, banned := range []string{"create-branch", "put-contents", "blob", "tree", "commit", "patch-ref", "pulls"} {
		if hasCall(forge.calls, banned) {
			t.Errorf("conflict path mutated the forge (%q): %v", banned, forge.calls)
		}
	}
}

// movedTemplateFile is the committed template.yaml after an upstream move:
// description AND model changed on main while the editor was open.
const movedTemplateFile = `# The PR review template — this file is the template's home.
apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: pr-review
spec:
  description: PR review UPSTREAM
  source:
    forge: github
    repo: golden-owner/golden-repo
    path: template.yaml
  agent:
    model: upstream-model
  reviewReady:
    label: needs-review
`

// proposeBodyWithBase builds a propose body carrying the Base Revision
// fields (#1113).
func proposeBodyWithBase(t *testing.T, document, baseSHA, baseDocument, resolve string) string {
	t.Helper()
	b := `{"document":` + mustQuote(document)
	if baseSHA != "" {
		b += `,"baseSha":` + mustQuote(baseSHA)
	}
	if baseDocument != "" {
		b += `,"baseDocument":` + mustQuote(baseDocument)
	}
	if resolve != "" {
		b += `,"resolve":` + mustQuote(resolve)
	}
	return b + `}`
}

// TestComponent_Propose_BaseConflict pins the 409 contract and both
// resolutions against the moved source:
//   - conflict → 409 JSON, per-file status, current-vs-base diff lines, no
//     forge mutation;
//   - Re-apply → the user's edits (base → proposed) spliced onto the NEW
//     file: upstream's untouched description survives, the user's model
//     edit lands;
//   - Force → the whole proposed document applied: upstream's description
//     is overwritten (the accepted silent merge);
//   - bad/missing resolution inputs → 400 before any forge mutation;
//   - no-conflict path byte-identical to the pre-#1113 engine.
func TestComponent_Propose_BaseConflict(t *testing.T) {
	ts, forge := newProposeServer(t)
	forge.currentSHA = "movedsha"
	forge.currentContent = movedTemplateFile

	// (a) Conflict detection: doc base "blobsha" ≠ current "movedsha".
	body := proposeBodyWithBase(t, editedDocument, "blobsha", committedTemplateFile, "")
	code, respBody := postProposeBody(t, ts, "pr-review", body)
	if code != http.StatusConflict {
		t.Fatalf("stale base: status = %d (%s), want 409", code, firstLine(respBody))
	}
	cf := parseConflict(t, respBody)
	if !cf.Conflict {
		t.Error("409 body does not carry conflict:true")
	}
	if len(cf.Files) != 1 || cf.Files[0].Path != "template.yaml" {
		t.Fatalf("conflict files = %+v, want one template.yaml entry", cf.Files)
	}
	f := cf.Files[0]
	if f.Status != "changed" || f.BaseSHA != "blobsha" || f.CurrentSHA != "movedsha" {
		t.Errorf("per-file status = %+v, want changed blobsha→movedsha", f)
	}
	if !strings.Contains(cf.Message, "template.yaml") {
		t.Errorf("message must name the stale file: %q", cf.Message)
	}
	// The structured diff is current-vs-base: base had mistral-small-latest
	// (removed), current has upstream-model (added).
	added, removed := map[string]bool{}, map[string]bool{}
	for _, l := range f.Diff {
		switch l.Kind {
		case "added":
			added[strings.TrimSpace(l.Text)] = true
		case "removed":
			removed[strings.TrimSpace(l.Text)] = true
		}
	}
	if !added["model: upstream-model"] || !removed["model: mistral-small-latest"] {
		t.Errorf("current-vs-base diff lines wrong: added=%v removed=%v", added, removed)
	}
	if !added["description: PR review UPSTREAM"] {
		t.Errorf("current-vs-base diff must include the upstream description change: added=%v", added)
	}
	assertNoForgeMutation(t, forge)

	// (b) Re-apply: the user edited model only (base → proposed = agent.model
	// patch) — applying it onto the new file keeps the upstream description.
	forge.calls = nil
	reapplyBody := proposeBodyWithBase(t, editedDocument, "blobsha", committedTemplateFile, "reapply")
	code, respBody = postProposeBody(t, ts, "pr-review", reapplyBody)
	if code != http.StatusOK {
		t.Fatalf("reapply: status = %d (%s), want 200", code, firstLine(respBody))
	}
	reapplied := decodeB64(forge.commitBody["content"].(string))
	if !strings.Contains(reapplied, "model: llama3:8b") || strings.Contains(reapplied, "mistral-small-latest") {
		t.Errorf("reapply did not land the user's edit:\n%s", reapplied)
	}
	if !strings.Contains(reapplied, "description: PR review UPSTREAM") {
		t.Errorf("reapply lost the upstream change to an untouched path:\n%s", reapplied)
	}
	if forge.commitBody["sha"] != "movedsha" {
		t.Errorf("reapply commit sha = %v, want the CURRENT blob sha (fast-forward guard) %q", forge.commitBody["sha"], "movedsha")
	}
	// The MR body diff shows the merged result, not the raw proposed
	// document (the upstream description must not appear as a removed line).
	prBody, _ := forge.prBody["body"].(string)
	if strings.Contains(prBody, "- description: PR review UPSTREAM") {
		t.Errorf("MR body diff shows the proposed document, not the merged result:\n%s", prBody)
	}

	// (c) Force: the whole proposed document wins — upstream's description
	// is overwritten (the silent merge the user accepted).
	forge.calls = nil
	forceBody := proposeBodyWithBase(t, editedDocument, "blobsha", committedTemplateFile, "force")
	code, respBody = postProposeBody(t, ts, "pr-review", forceBody)
	if code != http.StatusOK {
		t.Fatalf("force: status = %d (%s), want 200", code, firstLine(respBody))
	}
	forced := decodeB64(forge.commitBody["content"].(string))
	if !strings.Contains(forced, "model: llama3:8b") {
		t.Errorf("force did not land the proposed model:\n%s", forced)
	}
	if strings.Contains(forced, "UPSTREAM") || !strings.Contains(forced, "description: PR review\n") {
		t.Errorf("force must apply the whole document (upstream description overwritten):\n%s", forced)
	}

	// (d) Resolution input guards — before any forge mutation.
	forge.calls = nil
	if code, body := postProposeBody(t, ts, "pr-review", proposeBodyWithBase(t, editedDocument, "blobsha", "", "reapply")); code != http.StatusBadRequest {
		t.Errorf("reapply without baseDocument: status = %d (%s), want 400", code, firstLine(body))
	}
	if code, body := postProposeBody(t, ts, "pr-review", proposeBodyWithBase(t, editedDocument, "blobsha", committedTemplateFile, "merge")); code != http.StatusBadRequest {
		t.Errorf("unknown resolve: status = %d (%s), want 400", code, firstLine(body))
	}
	assertNoForgeMutation(t, forge)

	// (e) No-conflict path byte-identical: base == current. Compare the
	// commit produced WITH base fields against the pre-#1113 request (no
	// base fields at all).
	forge.currentSHA = ""
	forge.currentContent = ""
	forge.calls = nil
	if code, body := postProposeBody(t, ts, "pr-review", proposeBody(t, editedDocument, "")); code != http.StatusOK {
		t.Fatalf("legacy no-base propose: status = %d (%s), want 200", code, firstLine(body))
	}
	legacyCommit := decodeB64(forge.commitBody["content"].(string))
	forge.calls = nil
	if code, body := postProposeBody(t, ts, "pr-review", proposeBodyWithBase(t, editedDocument, "blobsha", committedTemplateFile, "")); code != http.StatusOK {
		t.Fatalf("no-conflict propose with base: status = %d (%s), want 200", code, firstLine(body))
	}
	baseCommit := decodeB64(forge.commitBody["content"].(string))
	if legacyCommit != baseCommit {
		t.Errorf("no-conflict path is not byte-identical to today's splice:\n--- legacy\n%s\n--- with base\n%s", legacyCommit, baseCommit)
	}
}

// TestComponent_Propose_PayloadConflict_NoPartialCommit: multi-file payload
// edits carry per-file bases; a conflict in ANY file fails the WHOLE
// propose with per-file status and ZERO forge mutations (no partial
// commits), even when the document itself is current.
func TestComponent_Propose_PayloadConflict_NoPartialCommit(t *testing.T) {
	ts, forge := newProposeServer(t)
	docPart := mustQuote(editedDocument)

	// (a) Document current + payload update with a stale base → 409 with
	// per-file statuses (doc ok, payload changed); nothing committed.
	body := `{"document":` + docPart + `,"baseSha":"blobsha","payloadFiles":[{"path":"tasks/pr-review.txt","content":"edited payload\n","create":false,"baseSha":"stale-tasks-sha"}]}`
	code, respBody := postProposeBody(t, ts, "pr-review", body)
	if code != http.StatusConflict {
		t.Fatalf("payload conflict: status = %d (%s), want 409", code, firstLine(respBody))
	}
	cf := parseConflict(t, respBody)
	if len(cf.Files) != 2 {
		t.Fatalf("conflict files = %d, want 2 (document + payload)", len(cf.Files))
	}
	if cf.Files[0].Path != "template.yaml" || cf.Files[0].Status != "ok" {
		t.Errorf("document entry = %+v, want ok", cf.Files[0])
	}
	if cf.Files[1].Path != "tasks/pr-review.txt" || cf.Files[1].Status != "changed" || cf.Files[1].CurrentSHA != "fileblob" {
		t.Errorf("payload entry = %+v, want changed with currentSha fileblob", cf.Files[1])
	}
	if !strings.Contains(cf.Message, "tasks/pr-review.txt") {
		t.Errorf("message must name the stale payload file: %q", cf.Message)
	}
	assertNoForgeMutation(t, forge)

	// (b) A create whose target already exists → 409 status exists.
	forge.calls = nil
	body = `{"document":` + docPart + `,"baseSha":"blobsha","payloadFiles":[{"path":"tasks/pr-review.txt","content":"x\n","create":true}]}`
	code, respBody = postProposeBody(t, ts, "pr-review", body)
	if code != http.StatusConflict {
		t.Fatalf("payload create over existing: status = %d (%s), want 409", code, firstLine(respBody))
	}
	cf = parseConflict(t, respBody)
	if cf.Files[1].Status != "exists" {
		t.Errorf("payload create-over-existing status = %q, want exists", cf.Files[1].Status)
	}
	assertNoForgeMutation(t, forge)

	// (c) An update whose target vanished → 409 status missing.
	forge.calls = nil
	body = `{"document":` + docPart + `,"baseSha":"blobsha","payloadFiles":[{"path":"tasks/gone.txt","content":"x\n","create":false,"baseSha":"somebase"}]}`
	code, respBody = postProposeBody(t, ts, "pr-review", body)
	if code != http.StatusConflict {
		t.Fatalf("payload update of missing file: status = %d (%s), want 409", code, firstLine(respBody))
	}
	cf = parseConflict(t, respBody)
	if cf.Files[1].Status != "missing" {
		t.Errorf("missing-payload status = %q, want missing", cf.Files[1].Status)
	}
	assertNoForgeMutation(t, forge)

	// (d) Matching bases → the multi-file propose proceeds (one tree-commit).
	forge.calls = nil
	body = `{"document":` + docPart + `,"baseSha":"blobsha","payloadFiles":[{"path":"tasks/pr-review.txt","content":"edited payload\n","create":false,"baseSha":"fileblob"}]}`
	code, respBody = postProposeBody(t, ts, "pr-review", body)
	if code != http.StatusOK {
		t.Fatalf("matching payload base: status = %d (%s), want 200", code, firstLine(respBody))
	}
	if !hasCall(forge.calls, "commit") || !hasCall(forge.calls, "pulls") {
		t.Errorf("clean multi-file propose did not commit: %v", forge.calls)
	}
}

// TestComponent_ProposeSourceBase pins the Base Revision capture route: the
// editor load reads the forge blob SHAs of the template document + every
// payload file it renders; a read-only identity is refused.
func TestComponent_ProposeSourceBase(t *testing.T) {
	ts, _ := newProposeServer(t)

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/templates/pr-review/source-base", nil)
	req.Header.Set("X-Harmostes-Dev-User", fixture.DevUser)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET source-base: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("source-base status = %d (%s), want 200", resp.StatusCode, firstLine(string(raw)))
	}
	var base struct {
		Path     string            `json:"path"`
		Document string            `json:"document"`
		Files    map[string]string `json:"files"`
	}
	if err := json.Unmarshal(raw, &base); err != nil {
		t.Fatalf("source-base response: %v\n%s", err, raw)
	}
	if base.Path != "template.yaml" || base.Document != "blobsha" {
		t.Errorf("document base = %q/%q, want template.yaml/blobsha", base.Path, base.Document)
	}
	if base.Files["tasks/pr-review.txt"] != "fileblob" {
		t.Errorf("payload base files = %v, want tasks/pr-review.txt=fileblob", base.Files)
	}

	// Read-only identity: refused before touching the forge.
	req2, _ := http.NewRequest(http.MethodGet, ts.URL+"/templates/pr-review/source-base", nil)
	req2.Header.Set("X-Forwarded-User", "reader")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("GET source-base (reader): %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Errorf("read-only source-base = %d, want 403", resp2.StatusCode)
	}
}

// TestComponent_Propose_ConflictPanel_DOM pins the conflict panel skeleton
// on the propose surface: the two ruled resolution buttons + the diff
// container exist (hidden until a 409), and the cluster-native page never
// renders them.
func TestComponent_Propose_ConflictPanel_DOM(t *testing.T) {
	ts, _ := newProposeServer(t)
	doc := getAsFixtureUser(t, ts, "/templates/pr-review")
	if n := doc.Find(`[data-testid="conflict-panel"]`).Length(); n != 1 {
		t.Fatalf("conflict panel = %d, want 1", n)
	}
	if _, hidden := doc.Find(`[data-testid="conflict-panel"]`).Attr("hidden"); !hidden {
		t.Error("conflict panel must start hidden (it only appears on a 409)")
	}
	for _, id := range []string{"conflict-reapply", "conflict-force", "conflict-heading", "conflict-files", "conflict-status"} {
		if n := doc.Find(`[data-testid="` + id + `"]`).Length(); n != 1 {
			t.Errorf("conflict hook %q count = %d, want 1", id, n)
		}
	}
	cn := getAsFixtureUser(t, ts, "/templates/scratch-template")
	if n := cn.Find(`[data-testid="conflict-panel"]`).Length(); n != 0 {
		t.Error("cluster-native page rendered the conflict panel — it has no propose surface")
	}
}
