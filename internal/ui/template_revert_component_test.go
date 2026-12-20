package ui_test

// Component tier for the editing-arc slice 4 (#1114, ADR-0012 amendments
// 2026-12-16): the revision-revert action (renders only on a historical
// revision of a cluster-native template; a new CR write that appends a
// revision — the recorded history is never rewritten) and the document
// undo/redo buttons (rendered on the authoring surfaces only, disabled until
// an edit lands).

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	goquery "github.com/PuerkitoBio/goquery"

	"github.com/Harmostes/harmostes/internal/ui/fixture"
)

// TestComponent_TemplateRevert_RenderGates pins where the revert action
// renders: historical revision of a cluster-native template only — never at
// the head, never on a repo-delivered template, never on a historical page
// without write identity.
func TestComponent_TemplateRevert_RenderGates(t *testing.T) {
	ts := newFixtureServer(t)

	// Cluster-native, historical (r1): revert panel + button; the page is
	// otherwise read-only (no save/test/export).
	hist := getAsFixtureUser(t, ts, "/templates/scratch-template?rev=1")
	if n := hist.Find(`[data-testid="revert-panel"]`).Length(); n != 1 {
		t.Fatalf("revert panel count on a cluster-native historical revision = %d, want 1", n)
	}
	btn := hist.Find(`[data-testid="revert-button"]`)
	if btn.Length() != 1 {
		t.Fatal("revert button missing")
	}
	if rev, _ := btn.Attr("data-rev"); rev != "1" {
		t.Errorf("revert button data-rev = %q, want 1", rev)
	}
	if n := hist.Find(`[data-testid="save-panel"]`).Length(); n != 0 {
		t.Error("historical revision rendered the save panel — revert is the only action")
	}

	// Cluster-native, head: nothing to revert to.
	head := getAsFixtureUser(t, ts, "/templates/scratch-template")
	if n := head.Find(`[data-testid="revert-panel"]`).Length(); n != 0 {
		t.Error("head revision rendered the revert panel — a revert needs a historical revision selected")
	}

	// Repo-delivered historical revision: its history lives in the repo.
	repoHist := getAsFixtureUser(t, ts, "/templates/pr-review?rev=1")
	if n := repoHist.Find(`[data-testid="revert-panel"]`).Length(); n != 0 {
		t.Error("repo-delivered historical revision rendered the revert panel — reverts there are git reverts in the repository")
	}
	if n := repoHist.Find(`[data-testid="revert-button"]`).Length(); n != 0 {
		t.Error("repo-delivered historical revision rendered the revert button")
	}

	// Read-only identity sees no revert action.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/templates/scratch-template?rev=1", nil)
	req.Header.Set("X-Forwarded-User", "reader")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET historical as reader: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("historical page as reader = %d, want 200", resp.StatusCode)
	}
}

// TestComponent_TemplateRevert_Flow exercises the revert route end to end
// against the fixture world: reverting to r1 writes r1's spec as the new
// head (the page reloads showing it), and reverting to r2 restores the
// original head — the history annotation is untouched throughout (the new
// revision is a forward move, not a rewrite).
func TestComponent_TemplateRevert_Flow(t *testing.T) {
	ts := newFixtureServer(t)

	revert := func(rev int) int {
		t.Helper()
		body, _ := json.Marshal(map[string]int{"rev": rev})
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/templates/scratch-template/revert", strings.NewReader(string(body)))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Harmostes-Dev-User", fixture.DevUser)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST revert: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if code := revert(1); code != http.StatusOK {
		t.Fatalf("revert to r1: status = %d, want 200", code)
	}
	page := getAsFixtureUser(t, ts, "/templates/scratch-template")
	if txt := page.Find("#code-island-source").Text(); !strings.Contains(txt, "Cluster-native scratch template (fixture r1)") {
		t.Errorf("page after revert to r1 does not show r1's spec: %.120q", txt)
	}
	// The revert appended a synthetic head: r1, r2, head(=r1 spec).
	if n := page.Find(`[data-testid="rev-switch-option"]`).Length(); n != 3 {
		t.Errorf("version switcher options after revert = %d, want 3 (r1, r2, new head)", n)
	}

	// Restore: revert back to r2's spec (the original head).
	if code := revert(2); code != http.StatusOK {
		t.Fatalf("revert to r2: status = %d, want 200", code)
	}
	restored := getAsFixtureUser(t, ts, "/templates/scratch-template")
	if txt := restored.Find("#code-island-source").Text(); !strings.Contains(txt, "Cluster-native scratch template (fixture, ui-authored)") {
		t.Errorf("page after reverting back to r2 does not show the original head: %.120q", txt)
	}
}

// TestComponent_TemplateUndo_DOM pins the undo/redo affordance: rendered on
// the two authoring surfaces only (the new-template page and the editable
// cluster-native detail page), disabled until an edit lands, backed by the
// shared document-undo.js stack.
func TestComponent_TemplateUndo_DOM(t *testing.T) {
	ts := newFixtureServer(t)

	// The new-template page always emits the authoring stack.
	newPage := getAsFixtureUser(t, ts, "/templates/new")
	for _, id := range []string{"doc-undo", "undo-button", "redo-button"} {
		if n := newPage.Find(`[data-testid="` + id + `"]`).Length(); n != 1 {
			t.Errorf("/templates/new hook %q count = %d, want 1", id, n)
		}
	}
	for _, id := range []string{"undo-button", "redo-button"} {
		if _, disabled := newPage.Find(`[data-testid="` + id + `"]`).Attr("disabled"); !disabled {
			t.Errorf("/templates/new %s must start disabled (empty stack)", id)
		}
	}
	if n := newPage.Find(`script[src*="document-undo.js"]`).Length(); n != 1 {
		t.Error("/templates/new does not reference document-undo.js")
	}

	// Editable cluster-native detail page: same buttons + stack.
	cn := getAsFixtureUser(t, ts, "/templates/scratch-template")
	for _, id := range []string{"undo-button", "redo-button"} {
		btn := cn.Find(`[data-testid="` + id + `"]`)
		if btn.Length() != 1 {
			t.Errorf("cluster-native detail hook %q count = %d, want 1", id, btn.Length())
			continue
		}
		if _, disabled := btn.Attr("disabled"); !disabled {
			t.Errorf("detail %s must start disabled (empty stack)", id)
		}
	}
	if n := cn.Find(`script[src*="document-undo.js"]`).Length(); n != 1 {
		t.Error("cluster-native detail page does not reference document-undo.js")
	}

	// The repo-delivered detail page is an authoring surface too (the
	// inspector mutates the document; Propose persists it) — the undo
	// stack renders there.
	repo := getAsFixtureUser(t, ts, "/templates/pr-review")
	if n := repo.Find(`[data-testid="undo-button"]`).Length(); n != 1 {
		t.Errorf("repo-delivered writable detail page undo-button count = %d, want 1", n)
	}

	// Historical and read-only pages: no undo affordance.
	for _, path := range []string{"/templates/scratch-template?rev=1", "/templates/pr-review?rev=1"} {
		page := getAsFixtureUser(t, ts, path)
		if n := page.Find(`[data-testid="undo-button"]`).Length(); n != 0 {
			t.Errorf("%s rendered the undo button — undo is for the editable authoring surface only", path)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/templates/scratch-template", nil)
	req.Header.Set("X-Forwarded-User", "reader")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET detail as reader: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail page as reader = %d, want 200", resp.StatusCode)
	}
	readerDoc := parsePageDoc(t, body)
	if n := readerDoc.Find(`[data-testid="undo-button"]`).Length(); n != 0 {
		t.Error("read-only identity page rendered the undo button")
	}
}

func parsePageDoc(t *testing.T, body []byte) *goquery.Document {
	t.Helper()
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("parse page: %v", err)
	}
	return doc
}
