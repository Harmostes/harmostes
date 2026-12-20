package graph

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
	"github.com/Harmostes/harmostes/internal/knowledge/wiki"
)

// writeWikiTree writes a {relpath: content} tree and returns its root.
func writeWikiTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func wikiImportNode(config string) v1alpha1.NodeSpec {
	return v1alpha1.NodeSpec{ID: "import", Type: v1alpha1.NodeTypeWikiImport, Config: []byte(config)}
}

func storeValidateNode(config string) v1alpha1.NodeSpec {
	return v1alpha1.NodeSpec{ID: "validate", Type: v1alpha1.NodeTypeStoreValidate, Config: []byte(config)}
}

// TestWikiImportExecutorImportsAndStamps: the node parses the checkout,
// writes the scope, stamps the unfolded repo identity, reports the
// evidence chain from the store's own audit rows, and resolves config
// templates from upstream outputs.
func TestWikiImportExecutorImportsAndStamps(t *testing.T) {
	workdir := t.TempDir()
	root := t.TempDir()
	wikiDir := writeWikiTree(t, map[string]string{
		"Home.md": "# Home\n\n- [A](./A)\n- [B](./B)\n",
		"A.md":    "# A\n\nSee [B](./B).\n\n## See also\n\n- [Home](./Home)\n- [B](./B)\n",
		"B.md":    "# B\n\nBack to [A](./A).\n",
	})
	exec := NewWikiImportExecutor(KnowledgeDirOpener(root))

	// Config via the documented template grammar (the clone node's outputs).
	node := wikiImportNode(`{"repo":"{{ nodes.clone.outputs.repo }}","dir":"{{ nodes.clone.outputs.dir }}","revision":"{{ nodes.clone.outputs.revision }}"}`)
	res, err := exec.Execute(context.Background(), node, NodeEnv{
		Workdir: workdir,
		Attempt: "att-wiki-1",
		Inputs: map[string]NodeOutputs{
			"clone": {"repo": "Harmostes/harmostes.wiki", "dir": wikiDir, "revision": "abc1234def0ffff"},
		},
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Status != StatusGreen {
		t.Fatalf("status = %s: %s", res.Status, res.Feedback)
	}
	if res.Outputs["scope"] != "wiki-harmostes-harmostes-wiki" {
		t.Errorf("scope = %v, want wiki-harmostes-harmostes-wiki", res.Outputs["scope"])
	}
	if res.Outputs["pages"] != "3" || res.Outputs["entities"] != "3" {
		t.Errorf("pages/entities = %v/%v, want 3/3", res.Outputs["pages"], res.Outputs["entities"])
	}
	if res.Outputs["revision"] != "abc1234def0ffff" {
		t.Errorf("revision = %v, want the clone's SHA", res.Outputs["revision"])
	}
	if res.Outputs["deadLinks"] != "0" {
		t.Errorf("deadLinks = %v, want 0", res.Outputs["deadLinks"])
	}
	if res.Envelope == nil || len(res.Envelope.References) == 0 {
		t.Fatalf("envelope missing evidence references — the store's audit rows are the evidence")
	}
	for _, ref := range res.Envelope.References {
		if ref.Kind != v1alpha1.EvidenceKindKnowledgeMutation || ref.Binding != "wiki-harmostes-harmostes-wiki" {
			t.Errorf("evidence ref = %+v, want a knowledge-mutation in the wiki scope", ref)
		}
	}
	if len(res.Envelope.Claims) != 1 || res.Envelope.Claims[0].Type != v1alpha1.ClaimKnowledgeScopeMutated {
		t.Errorf("claims = %+v, want the scope-mutated claim", res.Envelope.Claims)
	}

	// The identity stamp carries the RESOLVED repo (never the template
	// text — the KS-8 round-2 lesson).
	st, err := store.OpenReadOnly(context.Background(), root, "wiki-harmostes-harmostes-wiki")
	if err != nil {
		t.Fatalf("reopen scope: %v", err)
	}
	defer func() { _ = st.Close() }()
	ent, err := st.Entity(context.Background(), "wiki/A")
	if err != nil {
		t.Fatalf("entity wiki/A: %v", err)
	}
	if ent.Attributes[wiki.AttrIngestedRepo] != "Harmostes/harmostes.wiki" {
		t.Errorf("ingested_repo = %q, want the resolved repo", ent.Attributes[wiki.AttrIngestedRepo])
	}
	if ent.Attributes[wiki.AttrPath] != "A.md" {
		t.Errorf("path attribute = %q, want A.md", ent.Attributes[wiki.AttrPath])
	}
}

// TestWikiImportExecutorRefusals: the loud refusal paths — no opener, no
// attempt, unresolvable config, missing dir, empty checkout.
func TestWikiImportExecutorRefusals(t *testing.T) {
	dir := writeWikiTree(t, map[string]string{"Home.md": "# Home\n\n- [A](./A)\n", "A.md": "# A\n\nhi\n"})
	good := `{"repo":"acme/wiki","dir":"` + dir + `"}`

	t.Run("no opener", func(t *testing.T) {
		exec := NewWikiImportExecutor(nil)
		_, err := exec.Execute(context.Background(), wikiImportNode(good), NodeEnv{Attempt: "att", Workdir: t.TempDir()})
		if err == nil {
			t.Fatal("want refusal without a knowledge dir")
		}
	})
	t.Run("no attempt", func(t *testing.T) {
		exec := NewWikiImportExecutor(KnowledgeDirOpener(t.TempDir()))
		_, err := exec.Execute(context.Background(), wikiImportNode(good), NodeEnv{Workdir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), "Implementation Attempt") {
			t.Fatalf("want attempt refusal, got %v", err)
		}
	})
	t.Run("unresolved config", func(t *testing.T) {
		exec := NewWikiImportExecutor(KnowledgeDirOpener(t.TempDir()))
		_, err := exec.Execute(context.Background(), wikiImportNode(`{"repo":"","dir":""}`), NodeEnv{Attempt: "att", Workdir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), "must resolve repo and dir") {
			t.Fatalf("want config refusal, got %v", err)
		}
	})
	t.Run("missing dir", func(t *testing.T) {
		exec := NewWikiImportExecutor(KnowledgeDirOpener(t.TempDir()))
		_, err := exec.Execute(context.Background(), wikiImportNode(`{"repo":"acme/wiki","dir":"/tmp/does-not-exist-wiki"}`), NodeEnv{Attempt: "att", Workdir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Fatalf("want missing-dir refusal, got %v", err)
		}
	})
	t.Run("empty checkout", func(t *testing.T) {
		exec := NewWikiImportExecutor(KnowledgeDirOpener(t.TempDir()))
		empty := t.TempDir()
		_, err := exec.Execute(context.Background(), wikiImportNode(`{"repo":"acme/wiki","dir":"`+empty+`"}`), NodeEnv{Attempt: "att", Workdir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), "no markdown pages") {
			t.Fatalf("want empty-snapshot refusal, got %v", err)
		}
	})
}

// TestStoreValidateExecutorGreenAndRed: the gate is a RED node with
// findings as feedback on violations (not a system error), green over a
// clean imported wiki, and its outputs carry the counts.
func TestStoreValidateExecutorGreenAndRed(t *testing.T) {
	root := t.TempDir()
	cleanDir := writeWikiTree(t, map[string]string{
		"Home.md": "# Home\n\n- [A](./A)\n- [B](./B)\n",
		"A.md":    "# A\n\nSee [B](./B).\n\n## See see also\n\n- [B](./B)\n",
		"B.md":    "# B\n\nBack to [A](./A).\n",
	})
	imp := NewWikiImportExecutor(KnowledgeDirOpener(root))
	val := NewStoreValidateExecutor(KnowledgeDirOpener(root))
	cfg := `{"repo":"acme/wiki","dir":"` + cleanDir + `"}`
	if _, err := imp.Execute(context.Background(), wikiImportNode(cfg), NodeEnv{Attempt: "att-v", Workdir: t.TempDir()}); err != nil {
		t.Fatalf("import: %v", err)
	}
	res, err := val.Execute(context.Background(), storeValidateNode(cfg), NodeEnv{Attempt: "att-v", Workdir: t.TempDir()})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if res.Status != StatusGreen {
		t.Fatalf("clean wiki status = %s: %s", res.Status, res.Feedback)
	}
	if res.Outputs["green"] != true || res.Outputs["violations"] != "0" {
		t.Errorf("outputs = %v, want green with 0 violations", res.Outputs)
	}
	if strings.Contains(res.Feedback, "\n  - ") {
		t.Errorf("clean feedback lists findings: %q", res.Feedback)
	}
	// A read produces no evidence references.
	if res.Envelope != nil && len(res.Envelope.References) > 0 {
		t.Errorf("validate emitted evidence references: %+v", res.Envelope.References)
	}

	// Broken wiki: dead link + orphan + uncatalogued → RED with findings.
	brokenDir := writeWikiTree(t, map[string]string{
		"Home.md": "# Home\n\n- [A](./A)\n- [B](./B)\n",
		"A.md":    "# A\n\nSee [B](./B) and [Ghost](./Ghost).\n",
		"B.md":    "# B\n\nBack to [A](./A).\n",
		"C.md":    "# C\n\nNobody links me.\n",
	})
	bcfg := `{"repo":"acme/wiki","dir":"` + brokenDir + `"}`
	if _, err := imp.Execute(context.Background(), wikiImportNode(bcfg), NodeEnv{Attempt: "att-v2", Workdir: t.TempDir()}); err != nil {
		t.Fatalf("import broken: %v", err)
	}
	bad, err := val.Execute(context.Background(), storeValidateNode(bcfg), NodeEnv{Attempt: "att-v2", Workdir: t.TempDir()})
	if err != nil {
		t.Fatalf("validate broken: %v (a violation is a red node, not a system error)", err)
	}
	if bad.Status != StatusFailed {
		t.Fatalf("broken wiki status = %s, want failed", bad.Status)
	}
	if bad.Outputs["green"] != false {
		t.Errorf("green output = %v, want false", bad.Outputs["green"])
	}
	if bad.Outputs["deadLinks"] != "1" {
		t.Errorf("deadLinks = %v, want 1", bad.Outputs["deadLinks"])
	}
	for _, want := range []string{"dead-link", "orphan", "uncatalogued"} {
		if !strings.Contains(bad.Feedback, want) {
			t.Errorf("feedback missing %q:\n%s", want, bad.Feedback)
		}
	}
}

// TestWikiMaintenanceObjectiveKind: the graph's objective kind derives
// from its node types (KS-6's GraphObjectiveKinds law) — a wiki graph
// must not mint documentation-sync.
func TestWikiMaintenanceObjectiveKind(t *testing.T) {
	g := &v1alpha1.GraphSpec{Nodes: []v1alpha1.NodeSpec{
		{ID: "clone", Type: "plugin"},
		{ID: "import", Type: v1alpha1.NodeTypeWikiImport},
		{ID: "validate", Type: v1alpha1.NodeTypeStoreValidate},
	}}
	if got := v1alpha1.ObjectiveKindForGraph(g); got != v1alpha1.ObjectiveKindWikiMaintenance {
		t.Errorf("ObjectiveKindForGraph = %q, want %q", got, v1alpha1.ObjectiveKindWikiMaintenance)
	}
	if !v1alpha1.GraphHasKnowledgeNodes(g) {
		t.Error("GraphHasKnowledgeNodes = false for a wiki graph — the attempt knowledge label would be missing")
	}
}
