package ui_test

// Component tier for the editing-arc slice 1 (ADR-0012 amendments
// 2026-12-16, #1111): the derived provenance class (cluster-native /
// repo-delivered) rendered on the library + detail pages, and the
// cluster-native save path through the fixture world's live HTTP surface.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	goquery "github.com/PuerkitoBio/goquery"
)

// rowFor returns the library table row whose link names the template.
func rowFor(t *testing.T, doc *goquery.Document, name string) *goquery.Selection {
	t.Helper()
	var found *goquery.Selection
	doc.Find(`[data-testid="tpl-table"] tbody tr`).Each(func(_ int, tr *goquery.Selection) {
		if tr.Find(`[data-testid="tpl-row-link"]`).Text() == name {
			found = tr
		}
	})
	if found == nil {
		t.Fatalf("library table has no row for %q", name)
	}
	return found
}

// TestComponent_TemplateList_ProvenanceChips pins the class chip on every
// library row: the Flux-delivered fixture pr-review reads repo-delivered
// with its declared repo, the seeded ui-authored template reads
// cluster-native.
func TestComponent_TemplateList_ProvenanceChips(t *testing.T) {
	ts := newFixtureServer(t)
	doc := getAsFixtureUser(t, ts, "/templates")

	repoChip := rowFor(t, doc, "pr-review").Find(`[data-testid="tpl-provenance"]`)
	if repoChip.Length() != 1 {
		t.Fatal("pr-review row carries no provenance chip")
	}
	if got, _ := repoChip.Attr("data-provenance"); got != "repo-delivered" {
		t.Errorf("pr-review data-provenance = %q, want %q", got, "repo-delivered")
	}
	if txt := strings.TrimSpace(repoChip.Text()); txt != "repo: golden-owner/golden-repo" {
		t.Errorf("pr-review chip = %q, want the declared repo", txt)
	}

	cnChip := rowFor(t, doc, "scratch-template").Find(`[data-testid="tpl-provenance"]`)
	if cnChip.Length() != 1 {
		t.Fatal("scratch-template row carries no provenance chip")
	}
	if got, _ := cnChip.Attr("data-provenance"); got != "cluster-native" {
		t.Errorf("scratch-template data-provenance = %q, want %q", got, "cluster-native")
	}
	if txt := strings.TrimSpace(cnChip.Text()); txt != "ui-authored" {
		t.Errorf("scratch-template chip = %q, want ui-authored", txt)
	}
}

// TestComponent_TemplateDetail_ProvenanceClasses pins the detail-page split:
// repo-delivered = read-only island + propose escape hatch, NO save panel;
// cluster-native = editable island + save panel, NO propose panel.
func TestComponent_TemplateDetail_ProvenanceClasses(t *testing.T) {
	ts := newFixtureServer(t)

	// Repo-delivered (Flux-owned): view + propose escape hatch.
	repo := getAsFixtureUser(t, ts, "/templates/pr-review")
	if chip := testIDSelection(t, repo, "provenance-chip"); chip.Length() != 1 {
		t.Fatal("repo-delivered detail missing provenance chip")
	} else if txt := strings.TrimSpace(chip.Text()); txt != "repo: golden-owner/golden-repo" {
		t.Errorf("repo-delivered chip = %q", txt)
	}
	if n := repo.Find(`[data-testid="save-panel"]`).Length(); n != 0 {
		t.Error("repo-delivered template rendered a save panel — in-cluster edits would be reverted by Flux")
	}
	if n := repo.Find(`[data-testid="propose-panel"]`).Length(); n != 1 {
		t.Error("repo-delivered template lost the propose escape hatch")
	}
	if n := repo.Find(`[data-testid="save-panel"]`).Length(); n != 0 {
		t.Error("repo-delivered template rendered a save panel — in-cluster edits would be reverted by Flux")
	}
	if n := repo.Find(`[data-testid="export-panel"]`).Length(); n != 0 {
		t.Error("repo-delivered template rendered the export panel — it already lives in the repository")
	}
	if n := repo.Find(`[data-testid="test-panel"]`).Length(); n != 0 {
		t.Error("repo-delivered template rendered the cluster test panel — Test belongs to the cluster-native class")
	}
	if ro, _ := testIDSelection(t, repo, "code-island").Attr("data-readonly"); ro != "true" {
		t.Errorf("repo-delivered code island data-readonly = %q, want true", ro)
	}

	// Cluster-native (ui-authored): editable + save.
	cn := getAsFixtureUser(t, ts, "/templates/scratch-template")
	if chip := testIDSelection(t, cn, "provenance-chip"); chip.Length() != 1 {
		t.Fatal("cluster-native detail missing provenance chip")
	} else if got, _ := chip.Attr("data-provenance"); got != "cluster-native" {
		t.Errorf("cluster-native chip data-provenance = %q, want %q", got, "cluster-native")
	}
	if n := cn.Find(`[data-testid="save-panel"]`).Length(); n != 1 {
		t.Fatal("cluster-native template rendered no save panel")
	}
	if n := cn.Find(`[data-testid="save-button"]`).Length(); n != 1 {
		t.Error("cluster-native template rendered no save button")
	}
	if n := cn.Find(`[data-testid="propose-panel"]`).Length(); n != 0 {
		t.Error("cluster-native template rendered the propose panel — saving is its path, not the MR bridge")
	}
	// #1112: the cluster-native affordance set is Save / Test / Export —
	// test-panel (the throwaway-CR fast loop), export-panel (the sole UI
	// path into the repository, naming the configured document-mode
	// source), plus the shared test-loop glue.
	if n := cn.Find(`[data-testid="test-panel"]`).Length(); n != 1 {
		t.Error("cluster-native template rendered no test panel")
	}
	if n := cn.Find(`[data-testid="test-run"]`).Length(); n != 1 {
		t.Error("cluster-native template rendered no test-run button")
	}
	if n := cn.Find(`[data-testid="export-panel"]`).Length(); n != 1 {
		t.Fatal("cluster-native template rendered no export panel (the fixture source is document-mode)")
	}
	if n := cn.Find(`[data-testid="export-button"]`).Length(); n != 1 {
		t.Error("cluster-native template rendered no export button")
	}
	if src := testIDSelection(t, cn, "export-source"); src.Length() != 1 || !strings.Contains(src.Text(), "github:golden-owner/golden-repo") {
		t.Errorf("export-source must name the env template source, got %q", src.Text())
	}
	if n := cn.Find(`script[src*="template-test-glue.js"]`).Length(); n != 1 {
		t.Error("cluster-native detail page does not reference the shared test-loop glue")
	}
	if _, has := testIDSelection(t, cn, "code-island").Attr("data-readonly"); has {
		t.Error("cluster-native code island must mount editable (no data-readonly attribute)")
	}
	if n := cn.Find(`[data-testid="code-island-editable"]`).Length(); n != 1 {
		t.Error("cluster-native template rendered no editable chip")
	}
	html, _ := cn.Html()
	if !strings.Contains(html, "baseDocument") || !strings.Contains(html, "code-island-source") {
		t.Error("cluster-native page script must send the rendered document as baseDocument (the conflict predicate)")
	}

	// Historical revision of a cluster-native template: read-only, no save.
	hist := getAsFixtureUser(t, ts, "/templates/scratch-template?rev=1")
	if n := hist.Find(`[data-testid="save-panel"]`).Length(); n != 0 {
		t.Error("historical revision rendered the save panel")
	}
	if n := hist.Find(`[data-testid="test-panel"]`).Length(); n != 0 {
		t.Error("historical revision rendered the test panel — the fast loop runs the head document")
	}
	if n := hist.Find(`[data-testid="export-panel"]`).Length(); n != 0 {
		t.Error("historical revision rendered the export panel — export promotes the saved head")
	}
	if ro, _ := testIDSelection(t, hist, "code-island").Attr("data-readonly"); ro != "true" {
		t.Errorf("historical revision code island data-readonly = %q, want true", ro)
	}
}

// TestComponent_TemplateCreate_Flow exercises the new-file creation path end
// to end against the fixture world: POST /templates/new creates the
// cluster-native CR (owner stamped, provenance labelled), and the detail
// page it redirects to renders the cluster-native affordance set — Save,
// Test, Export. The retired propose-new shortcut never appears.
func TestComponent_TemplateCreate_Flow(t *testing.T) {
	ts := newFixtureServer(t)
	doc := `apiVersion: harmostes.dev/v1alpha1
kind: WorkflowTemplate
metadata:
  name: fresh-template
spec:
  description: fresh via the component tier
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
	body, _ := json.Marshal(map[string]string{"document": doc})
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/templates/new", strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Harmostes-Dev-User", "fixture-user")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST create: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create: status = %d, want 200", resp.StatusCode)
	}
	var out map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if out["redirect"] != "/templates/fresh-template" {
		t.Errorf("redirect = %q, want /templates/fresh-template", out["redirect"])
	}

	detail := getAsFixtureUser(t, ts, out["redirect"])
	if chip := testIDSelection(t, detail, "provenance-chip"); chip.Length() != 1 {
		t.Fatal("created template detail missing provenance chip")
	} else if got, _ := chip.Attr("data-provenance"); got != "cluster-native" {
		t.Errorf("created template class = %q, want cluster-native", got)
	}
	for _, id := range []string{"save-panel", "test-panel", "export-panel", "test-run", "export-button"} {
		if n := detail.Find(fmt.Sprintf(`[data-testid="%s"]`, id)).Length(); n != 1 {
			t.Errorf("created template detail hook %q count = %d, want 1", id, n)
		}
	}
	if n := detail.Find(`[data-testid="propose-panel"]`).Length(); n != 0 {
		t.Error("created cluster-native template rendered the propose panel")
	}
	if txt := detail.Find("#code-island-source").Text(); !strings.Contains(txt, "fresh via the component tier") {
		t.Errorf("detail document lacks the created spec: %.120q", txt)
	}
}

// TestComponent_TemplateSave_ClusterNativeFlow exercises the save route end
// to end against the fixture world: edit the page's document, POST with the
// rendered resourceVersion, reload the page and see the new spec. A second
// POST with the now-stale RV is refused with 409.
func TestComponent_TemplateSave_ClusterNativeFlow(t *testing.T) {
	ts := newFixtureServer(t)
	page := getAsFixtureUser(t, ts, "/templates/scratch-template")
	docText := page.Find("#code-island-source").Text()
	if !strings.Contains(docText, "Cluster-native scratch template (fixture, ui-authored)") {
		t.Fatalf("fixture document source unexpected: %s", docText)
	}
	edited := strings.Replace(docText, "Cluster-native scratch template (fixture, ui-authored)", "Saved via the component test", 1)

	body, _ := json.Marshal(map[string]string{"document": edited, "baseDocument": docText})
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/templates/scratch-template/save", strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Harmostes-Dev-User", "fixture-user")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST save: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save: status = %d, want 200", resp.StatusCode)
	}

	after := getAsFixtureUser(t, ts, "/templates/scratch-template")
	if txt := after.Find("#code-island-source").Text(); !strings.Contains(txt, "Saved via the component test") {
		t.Error("reloaded page does not show the saved description")
	}
	if n := after.Find(`[data-testid="provenance-chip"]`).Length(); n != 1 {
		t.Error("provenance chip lost after save — server-owned labels must survive")
	}

	// Stale base (the editor still holds the pre-save document) → 409.
	stale, _ := json.Marshal(map[string]string{"document": edited, "baseDocument": docText})
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/templates/scratch-template/save", strings.NewReader(string(stale)))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Harmostes-Dev-User", "fixture-user")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("POST stale save: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusConflict {
		t.Errorf("stale save: status = %d, want 409", resp2.StatusCode)
	}
}
