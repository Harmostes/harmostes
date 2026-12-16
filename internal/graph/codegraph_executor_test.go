package graph

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
)

// codegraphFixtureDir is the KS-5 vendored snapshot fixture — a coherent
// receipt+facts pair the executor tests reuse (the same bytes the codegraph
// package's own golden tests pin).
const codegraphFixtureDir = "../knowledge/codegraph/testdata/snapshot"

// stubEnola writes an executable that ignores its args and copies the
// fixture snapshot into the --out dir ($4). This is the same stub pattern
// the codegraph package uses: the real binary's behavior is enola's
// contract, already pinned by the fixture golden tests.
func stubEnola(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "enola")
	fixture, err := filepath.Abs(codegraphFixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nmkdir -p \"$2\" \"$4\"\ncp \"" + fixture + "\"/* \"$4\"/\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// codegraphNode is the graph-native node spec the template ships.
func codegraphNode(config string) v1alpha1.NodeSpec {
	return v1alpha1.NodeSpec{
		ID:     "snapshot",
		Type:   v1alpha1.NodeTypeCodeGraph,
		Config: []byte(config),
	}
}

// openCodeGraphStore opens a real ScopeStore rooted in dir.
func openCodeGraphStore(dir string) KnowledgeStoreOpener {
	return KnowledgeDirOpener(dir)
}

func TestCodeGraphExecutorImportsVerifiedSnapshot(t *testing.T) {
	bin := stubEnola(t)
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+"/usr/bin:/bin")

	workdir := t.TempDir()
	root := t.TempDir()
	exec := NewCodeGraphExecutor(openCodeGraphStore(root))

	repoDir := filepath.Join(workdir, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	node := codegraphNode(`{"repo":"tibrezus/Harmostes","dir":"` + repoDir + `","out":"` + workdir + `/snap"}`)
	res, err := exec.Execute(context.Background(), node, NodeEnv{
		Workdir: workdir,
		Attempt: "att-codegraph-1",
		Inputs:  map[string]NodeOutputs{},
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Status != StatusGreen {
		t.Fatalf("status = %s, want green (feedback: %s)", res.Status, res.Feedback)
	}
	if res.Outputs["scope"] != "codegraph-tibrezus-harmostes-abc1234def0" {
		t.Errorf("scope = %v, want the repo+SHA slug from the receipt's commit", res.Outputs["scope"])
	}
	if res.Outputs["revision"] != "abc1234def0" {
		t.Errorf("revision = %v, want the receipt's git commit", res.Outputs["revision"])
	}
	if res.Outputs["entities"] != "6" {
		t.Errorf("entities = %v, want 6 (the fixture's fact count)", res.Outputs["entities"])
	}

	// The store rows carry the CALLING node's identity — the evidence
	// chain joins back to this attempt by the (attempt, node, inputSHA)
	// triple the node's own outputs state (KS-5's importProvenance
	// hardcoded "codegraph/import"; the KS-6 amendment makes the caller
	// stamp and the outputs carry the join key).
	st, err := openCodeGraphStore(root)(context.Background(), "codegraph-tibrezus-harmostes-abc1234def0")
	if err != nil {
		t.Fatalf("open scope: %v", err)
	}
	defer func() { _ = st.Close() }()
	rows, err := st.MutationsFor(context.Background(), model.Provenance{
		Attempt:  "att-codegraph-1",
		Node:     "snapshot",
		InputSHA: res.Outputs["factsSHA"].(string),
	})
	if err != nil {
		t.Fatalf("mutations: %v", err)
	}
	if len(rows) == 0 {
		t.Error("no audit rows under (attempt=snapshot node) — evidence chain broken")
	}
}

func TestCodeGraphExecutorRefusals(t *testing.T) {
	t.Run("binary absent refuses with operator instruction", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir()) // no enola anywhere on PATH
		exec := NewCodeGraphExecutor(openCodeGraphStore(t.TempDir()))
		_, err := exec.Execute(context.Background(), codegraphNode(`{"repo":"r","dir":"/tmp/x"}`), NodeEnv{Attempt: "att", Workdir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), "not on PATH") {
			t.Fatalf("missing vendored binary must refuse loudly, got %v", err)
		}
	})

	t.Run("nil opener refuses with the knowledge-disabled instruction", func(t *testing.T) {
		bin := stubEnola(t)
		t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+"/usr/bin:/bin")
		exec := NewCodeGraphExecutor(nil)
		_, err := exec.Execute(context.Background(), codegraphNode(`{"repo":"r","dir":"/tmp/x"}`), NodeEnv{Attempt: "att", Workdir: t.TempDir()})
		if err == nil {
			t.Fatal("nil opener must refuse (knowledge nodes disabled)")
		}
	})

	t.Run("unresolved repo/dir refuse before any work", func(t *testing.T) {
		t.Setenv("PATH", "/usr/bin:/bin")
		exec := NewCodeGraphExecutor(openCodeGraphStore(t.TempDir()))
		_, err := exec.Execute(context.Background(), codegraphNode(`{"repo":"","dir":""}`), NodeEnv{Attempt: "att", Workdir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), "must resolve repo and dir") {
			t.Fatalf("unresolved config must refuse, got %v", err)
		}
	})

	t.Run("callerless attempt refuses (store lineage is attempt-scoped)", func(t *testing.T) {
		bin := stubEnola(t)
		t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+"/usr/bin:/bin")
		exec := NewCodeGraphExecutor(openCodeGraphStore(t.TempDir()))
		_, err := exec.Execute(context.Background(), codegraphNode(`{"repo":"r","dir":"/tmp/x"}`), NodeEnv{Workdir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), "HARMOSTES_ATTEMPT") {
			t.Fatalf("callerless execution must refuse, got %v", err)
		}
	})

	t.Run("empty snapshot refuses (a vacuum is not a green node)", func(t *testing.T) {
		// A stub whose snapshot has a VALID receipt but zero facts.
		workdir := t.TempDir()
		out := filepath.Join(workdir, "snap")
		if err := os.MkdirAll(out, 0o755); err != nil {
			t.Fatal(err)
		}
		// sha256 of an empty file:
		emptySHA := "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		receipt := `{"snapshot_id":"sha256:empty","format_version":1,"enola_version":"0.5.8","generated_at":"2026-12-16T00:00:00Z","git":{"commit":"deadbeef0000"},"quality":{"parse_errors":0,"files_seen":0},"output_hashes":{"facts.jsonl":"` + emptySHA + `"}}`
		if err := os.WriteFile(filepath.Join(out, "receipt.json"), []byte(receipt), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, "facts.jsonl"), []byte(""), 0o644); err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(t.TempDir(), "enola")
		script := "#!/bin/sh\nmkdir -p \"$4\"\nexit 0\n" // writes the dir, leaves it empty of facts? no — the fixture copy is skipped, facts absent
		_ = script
		// The stub must write a VALID-but-empty snapshot: receipt above is
		// already in place because out == the dir we prepared; the stub
		// must not clobber it.
		passive := "#!/bin/sh\nexit 0\n"
		if err := os.WriteFile(bin, []byte(passive), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+"/usr/bin:/bin")

		if err := os.MkdirAll(filepath.Join(workdir, "repo"), 0o755); err != nil {
			t.Fatal(err)
		}
		exec := NewCodeGraphExecutor(openCodeGraphStore(t.TempDir()))
		_, err := exec.Execute(context.Background(), codegraphNode(`{"repo":"r","dir":"`+workdir+`/repo","out":"`+out+`"}`), NodeEnv{Attempt: "att", Workdir: workdir})
		if err == nil || !strings.Contains(err.Error(), "0 entities") {
			t.Fatalf("empty snapshot must refuse, got %v", err)
		}
	})
}

func TestCodeGraphExecutorResolvesConfigTemplates(t *testing.T) {
	bin := stubEnola(t)
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+"/usr/bin:/bin")

	workdir := t.TempDir()
	exec := NewCodeGraphExecutor(openCodeGraphStore(t.TempDir()))

	// The documented grammar (#1083) — config strings resolve against the
	// prepare node's outputs before validation.
	repoDir := filepath.Join(workdir, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	node := codegraphNode(`{"repo":"{{ nodes.prepare.outputs.repo }}","dir":"{{ nodes.prepare.outputs.dir }}","out":"` + workdir + `/snap"}`)
	res, err := exec.Execute(context.Background(), node, NodeEnv{
		Workdir: workdir,
		Attempt: "att-tpl",
		Inputs: map[string]NodeOutputs{
			"prepare": {"repo": "tibrezus/Harmostes", "dir": filepath.Join(workdir, "repo")},
		},
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Outputs["scope"] != "codegraph-tibrezus-harmostes-abc1234def0" {
		t.Errorf("scope = %v, want the template-resolved repo+SHA slug", res.Outputs["scope"])
	}
}
