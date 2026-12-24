package graph

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
	"github.com/Harmostes/harmostes/internal/ops"
)

const (
	validateTestRepo = "acme/widget"
	validateTestSHA  = "abc1234def0"
)

// seedValidateScope opens the codegraph scope for repo@sha and writes the
// supplied entities/relations into it — the read side (ops cycles) is tested
// against what the real store holds.
func seedValidateScope(t *testing.T, dir, repo, sha string, ents []model.EntityWrite, rels []model.RelationWrite) {
	t.Helper()
	prov := model.Provenance{Attempt: "att-validate-test", Node: "snapshot", InputSHA: "test-input", At: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	for i := range ents {
		ents[i].Provenance = prov
		// GraphQuery checks scope identity exactly as the importer stamps it.
		if ents[i].Attributes == nil {
			ents[i].Attributes = map[string]string{}
		}
		ents[i].Attributes["ingested_repo"] = repo
		ents[i].Attributes["revision"] = sha
		if _, ok := ents[i].Attributes["file"]; !ok {
			ents[i].Attributes["file"] = ""
		}
	}
	for i := range rels {
		rels[i].Provenance = prov
	}
	st, err := store.Open(context.Background(), dir, codegraph.ScopeFor(repo, sha))
	if err != nil {
		t.Fatalf("open scope: %v", err)
	}
	defer func() { _ = st.Close() }()
	if err := st.ApplyBatch(context.Background(), ents, rels); err != nil {
		t.Fatalf("apply batch: %v", err)
	}
}

func validateQuery(dir string) GraphQueryFunc {
	return ops.NewWithClientAndKnowledge(nil, "test", nil, dir).GraphQuery
}

func validateNode(cfg string) v1alpha1.NodeSpec {
	return v1alpha1.NodeSpec{
		ID:     "validate",
		Type:   v1alpha1.NodeTypeCodeGraphValidate,
		Config: []byte(cfg),
	}
}

func validateEnv(inputs map[string]NodeOutputs) NodeEnv {
	if inputs == nil {
		inputs = map[string]NodeOutputs{}
	}
	return NodeEnv{Attempt: "att-validate-test", Inputs: inputs}
}

func TestCodeGraphValidateRedOnCycles(t *testing.T) {
	dir := t.TempDir()
	seedValidateScope(t, dir,
		validateTestRepo, validateTestSHA,
		[]model.EntityWrite{
			{ID: "pkg-a", Kind: "module", Name: "a", Attributes: map[string]string{"file": "pkg/a.go", "line": "3"}},
			{ID: "pkg-b", Kind: "module", Name: "b", Attributes: map[string]string{"file": "pkg/b.go", "line": "7"}},
			{ID: "pkg-self", Kind: "module", Name: "self", Attributes: map[string]string{"file": "pkg/self.go", "line": "1"}},
			{ID: "orphan", Kind: "symbol", Name: "lonely", Attributes: map[string]string{"file": "pkg/lonely.go"}},
		},
		[]model.RelationWrite{
			{FromID: "pkg-a", ToID: "pkg-b", Kind: "imports"},
			{FromID: "pkg-b", ToID: "pkg-a", Kind: "imports"},
			{FromID: "pkg-self", ToID: "pkg-self", Kind: "imports"},
		})

	exec := NewCodeGraphValidateExecutor(validateQuery(dir))
	res, err := exec.Execute(context.Background(), validateNode(`{"repo":"`+validateTestRepo+`","sha":"`+validateTestSHA+`"}`), validateEnv(nil))
	if err != nil {
		t.Fatalf("RED finding must not be a system error, got %v", err)
	}
	if res.Status != StatusFailed {
		t.Fatalf("status = %s, want failed (a cycle is a RED gate)", res.Status)
	}
	if res.Outputs["scope"] != codegraph.ScopeFor(validateTestRepo, validateTestSHA) {
		t.Errorf("scope = %q", res.Outputs["scope"])
	}
	if res.Outputs["green"] != "false" || res.Outputs["cycles"] != "2" || res.Outputs["entities"] != "3" {
		t.Errorf("outputs = green:%q cycles:%q entities:%q, want false/2/3", res.Outputs["green"], res.Outputs["cycles"], res.Outputs["entities"])
	}
	for _, want := range []string{
		"2 cycle(s)",
		"cycle 1 (2 entities): a (module, pkg/a.go:3), b (module, pkg/b.go:7)",
		"cycle 2 (1 entities): self (module, pkg/self.go:1)",
	} {
		if !strings.Contains(res.Feedback, want) {
			t.Errorf("feedback missing %q:\n%s", want, res.Feedback)
		}
	}
	// A read is not evidence: the gate must assert no claims and reference
	// no evidence rows.
	if res.Envelope != nil && (len(res.Envelope.Claims) > 0 || len(res.Envelope.References) > 0) {
		t.Errorf("gate is a read: want no claims/references, got %+v", res.Envelope)
	}
}

func TestCodeGraphValidateGreenOnAcyclic(t *testing.T) {
	dir := t.TempDir()
	seedValidateScope(t, dir,
		validateTestRepo, validateTestSHA,
		[]model.EntityWrite{
			{ID: "pkg-a", Kind: "module", Name: "a", Attributes: map[string]string{"file": "pkg/a.go"}},
			{ID: "pkg-b", Kind: "module", Name: "b", Attributes: map[string]string{"file": "pkg/b.go"}},
		},
		[]model.RelationWrite{
			{FromID: "pkg-a", ToID: "pkg-b", Kind: "imports"},
		})
	exec := NewCodeGraphValidateExecutor(validateQuery(dir))
	res, err := exec.Execute(context.Background(), validateNode(`{"repo":"`+validateTestRepo+`","sha":"`+validateTestSHA+`"}`), validateEnv(nil))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Status != StatusGreen {
		t.Fatalf("status = %s, want green (%s)", res.Status, res.Feedback)
	}
	if res.Outputs["green"] != "true" || res.Outputs["cycles"] != "0" || res.Outputs["entities"] != "0" {
		t.Errorf("outputs = %v", res.Outputs)
	}
	if !strings.Contains(res.Feedback, "0 cycle(s)") {
		t.Errorf("feedback = %q, want the zero-cycles verdict", res.Feedback)
	}
	if strings.Contains(res.Feedback, "cycle 1") {
		t.Errorf("green feedback must not list cycles: %q", res.Feedback)
	}
}

func TestCodeGraphValidateNoteWhenVocabularyAbsent(t *testing.T) {
	dir := t.TempDir()
	seedValidateScope(t, dir,
		validateTestRepo, validateTestSHA,
		[]model.EntityWrite{
			{ID: "fn-a", Kind: "symbol", Name: "a"},
			{ID: "fn-b", Kind: "symbol", Name: "b"},
		},
		[]model.RelationWrite{
			{FromID: "fn-a", ToID: "fn-b", Kind: "calls"},
		})
	exec := NewCodeGraphValidateExecutor(validateQuery(dir))
	res, err := exec.Execute(context.Background(), validateNode(`{"repo":"`+validateTestRepo+`","sha":"`+validateTestSHA+`"}`), validateEnv(nil))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Status != StatusGreen {
		t.Fatalf("status = %s, want green (%s)", res.Status, res.Feedback)
	}
	if res.Outputs["cycles"] != "0" {
		t.Errorf("outputs = %v, want cycles=0", res.Outputs)
	}
	// NodeOutputs is map[string]any: a missing key yields nil, never "" —
	// assert the string value (RED probe: deleting the assignment must fail).
	if note, ok := res.Outputs["note"].(string); !ok || note == "" {
		t.Errorf("outputs = %v, want the vocabulary note surfaced in outputs", res.Outputs)
	}
	if !strings.Contains(res.Feedback, "no import/dependency relations") {
		t.Errorf("feedback must carry the honest qualifier: %q", res.Feedback)
	}
}

func TestCodeGraphValidateFeedbackCap(t *testing.T) {
	dir := t.TempDir()
	var ents []model.EntityWrite
	var rels []model.RelationWrite
	for i := 0; i < codegraphValidateFeedbackCap+3; i++ {
		id := "loop-" + string(rune('a'+i%26)) + "-" + string(rune('a'+i/26))
		ents = append(ents, model.EntityWrite{ID: id, Kind: "module", Name: id})
		rels = append(rels, model.RelationWrite{FromID: id, ToID: id, Kind: "imports"})
	}
	seedValidateScope(t, dir, validateTestRepo, validateTestSHA, ents, rels)

	exec := NewCodeGraphValidateExecutor(validateQuery(dir))
	res, err := exec.Execute(context.Background(), validateNode(`{"repo":"`+validateTestRepo+`","sha":"`+validateTestSHA+`"}`), validateEnv(nil))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Status != StatusFailed {
		t.Fatalf("status = %s, want failed", res.Status)
	}
	if res.Outputs["cycles"] != "28" {
		t.Fatalf("cycles output = %q, want 28", res.Outputs["cycles"])
	}
	if strings.Count(res.Feedback, "cycle ") != codegraphValidateFeedbackCap {
		t.Errorf("listed cycles = %d, want the cap %d", strings.Count(res.Feedback, "cycle "), codegraphValidateFeedbackCap)
	}
	if !strings.Contains(res.Feedback, "… and 3 more") {
		t.Errorf("feedback must say how many cycles were not listed: %q", res.Feedback)
	}
}

func TestCodeGraphValidateResolvesTemplatedConfig(t *testing.T) {
	dir := t.TempDir()
	seedValidateScope(t, dir,
		validateTestRepo, validateTestSHA,
		[]model.EntityWrite{{ID: "x", Kind: "symbol", Name: "x"}},
		nil)
	exec := NewCodeGraphValidateExecutor(validateQuery(dir))
	node := validateNode(`{"repo":"{{ nodes.clone.outputs.repo }}","sha":"{{ nodes.snapshot.outputs.revision }}"}`)
	inputs := map[string]NodeOutputs{
		"clone":    {"repo": validateTestRepo},
		"snapshot": {"revision": validateTestSHA},
	}
	res, err := exec.Execute(context.Background(), node, validateEnv(inputs))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Status != StatusGreen {
		t.Fatalf("status = %s, feedback = %s", res.Status, res.Feedback)
	}
	if res.Outputs["scope"] != codegraph.ScopeFor(validateTestRepo, validateTestSHA) {
		t.Errorf("scope = %q — the templated config did not resolve", res.Outputs["scope"])
	}
}

func TestCodeGraphValidateRefusals(t *testing.T) {
	dir := t.TempDir()
	seedValidateScope(t, dir,
		validateTestRepo, validateTestSHA,
		[]model.EntityWrite{{ID: "x", Kind: "symbol", Name: "x"}}, nil)

	// No knowledge root wired: loud operator-facing refusal, not a guess.
	exec := NewCodeGraphValidateExecutor(nil)
	_, err := exec.Execute(context.Background(), validateNode(`{"repo":"r","sha":"abc1234def0"}`), validateEnv(nil))
	if err == nil || !strings.Contains(err.Error(), "HARMOSTES_KNOWLEDGE_DIR") {
		t.Fatalf("nil query func must say how to wire the store, got %v", err)
	}

	live := NewCodeGraphValidateExecutor(validateQuery(dir))

	// Unresolved config (a template with no upstream output).
	res, err := live.Execute(context.Background(), validateNode(`{"repo":"{{ nodes.clone.outputs.repo }}","sha":""}`), validateEnv(nil))
	if err == nil || res.Status != StatusFailed || !strings.Contains(err.Error(), "must resolve repo and sha") {
		t.Fatalf("unresolved config: res=%+v err=%v", res, err)
	}

	// Unknown revision: the ops refusal propagates as a system error (a gate
	// over a graph that does not exist cannot pass).
	res, err = live.Execute(context.Background(), validateNode(`{"repo":"`+validateTestRepo+`","sha":"deadbeef999"}`), validateEnv(nil))
	if err == nil || res.Status != StatusFailed || !strings.Contains(err.Error(), "no code-graph scope") {
		t.Fatalf("unknown revision: res=%+v err=%v", res, err)
	}

	// Strict config: a typo'd field is refused, not ignored.
	_, err = live.Execute(context.Background(), validateNode(`{"repo":"r","sha":"abc1234def0","cyclez":true}`), validateEnv(nil))
	if err == nil {
		t.Fatal("unknown config field must be refused")
	}
}

// TestCodeGraphValidateWiredAfterCodeGraphNode pins the import-gate wiring:
// the codegraph node imports the fixture snapshot, the gate resolves its pin
// from that node's `revision` output and validates the same scope through
// the real ops core.
func TestCodeGraphValidateWiredAfterCodeGraphNode(t *testing.T) {
	bin := stubEnola(t)
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+"/usr/bin:/bin")

	workdir := t.TempDir()
	root := t.TempDir()
	repoDir := filepath.Join(workdir, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	reg := NewDefaultRegistry(Dependencies{
		KnowledgeStores: KnowledgeDirOpener(root),
		GraphQuery:      validateQuery(root),
	})
	g := v1alpha1.GraphSpec{
		Nodes: []v1alpha1.NodeSpec{
			{
				ID:     "snapshot",
				Type:   v1alpha1.NodeTypeCodeGraph,
				Config: []byte(`{"repo":"tibrezus/Harmostes","dir":"` + repoDir + `","out":"` + workdir + `/snap"}`),
			},
			{
				ID:     "validate",
				Type:   v1alpha1.NodeTypeCodeGraphValidate,
				Config: []byte(`{"repo":"tibrezus/Harmostes","sha":"{{ nodes.snapshot.outputs.revision }}"}`),
			},
		},
		Edges: []v1alpha1.EdgeSpec{{From: "snapshot", To: "validate"}},
	}
	e := NewGraphExecutor(reg, nil, WithRunID("run-gate"), WithAttemptName("att-gate-pipeline"))
	res, err := e.Execute(context.Background(), g, "gate-wiring")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status != StatusGreen {
		t.Fatalf("pipeline status = %s (%s)", res.Status, res.Message)
	}
	gate := res.NodeResults["validate"]
	if gate.Status != StatusGreen {
		t.Fatalf("gate status = %s: %s", gate.Status, gate.Feedback)
	}
	if gate.Outputs["scope"] != "codegraph-tibrezus-harmostes-abc1234def0" {
		t.Errorf("gate scope = %q — the pin did not resolve from snapshot.outputs.revision", gate.Outputs["scope"])
	}
	if gate.Outputs["green"] != "true" {
		t.Errorf("gate output green = %q", gate.Outputs["green"])
	}
	if env := res.NodeEnvelopes["validate"]; len(env.Claims) != 0 || len(env.References) != 0 {
		t.Errorf("gate envelope must carry no claims/references, got %d/%d", len(env.Claims), len(env.References))
	}
}
