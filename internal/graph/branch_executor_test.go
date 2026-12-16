package graph

import (
	"context"
	"testing"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

func TestBranchExecutorTrue(t *testing.T) {
	exec := NewBranchExecutor()

	node := v1alpha1.NodeSpec{
		ID:   "check",
		Type: "branch",
		Config: mustJSON(t, BranchNodeConfig{
			Condition: "{{ index (index .Nodes \"prepare\") \"changed\" }}",
		}),
	}

	env := NodeEnv{
		Inputs: map[string]NodeOutputs{
			"prepare": {"changed": "true"},
		},
	}

	result, err := exec.Execute(context.Background(), node, env)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != StatusGreen {
		t.Errorf("status = %q, want green", result.Status)
	}
	if changed, ok := result.Outputs["changed"].(bool); !ok || !changed {
		t.Errorf("changed = %v, want true", result.Outputs["changed"])
	}
}

func TestBranchExecutorFalse(t *testing.T) {
	exec := NewBranchExecutor()

	node := v1alpha1.NodeSpec{
		ID:   "check",
		Type: "branch",
		Config: mustJSON(t, BranchNodeConfig{
			Condition: "{{ index (index .Nodes \"prepare\") \"changed\" }}",
		}),
	}

	env := NodeEnv{
		Inputs: map[string]NodeOutputs{
			"prepare": {"changed": "false"},
		},
	}

	result, err := exec.Execute(context.Background(), node, env)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if changed, ok := result.Outputs["changed"].(bool); !ok || changed {
		t.Errorf("changed = %v, want false", result.Outputs["changed"])
	}
}

func TestBranchExecutorMissingNode(t *testing.T) {
	exec := NewBranchExecutor()

	node := v1alpha1.NodeSpec{
		ID:   "check",
		Type: "branch",
		Config: mustJSON(t, BranchNodeConfig{
			Condition: "{{ index (index .Nodes \"nonexistent\") \"changed\" }}",
		}),
	}

	result, err := exec.Execute(context.Background(), node, NodeEnv{Inputs: map[string]NodeOutputs{}})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	// Missing node → template error → false
	if changed, ok := result.Outputs["changed"].(bool); !ok || changed {
		t.Errorf("changed = %v, want false on missing node", result.Outputs["changed"])
	}
}

func TestBranchExecutorEmptyCondition(t *testing.T) {
	exec := NewBranchExecutor()

	node := v1alpha1.NodeSpec{
		ID:     "check",
		Type:   "branch",
		Config: mustJSON(t, BranchNodeConfig{Condition: ""}),
	}

	result, err := exec.Execute(context.Background(), node, NodeEnv{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if changed, ok := result.Outputs["changed"].(bool); !ok || changed {
		t.Errorf("changed = %v, want false on empty condition", result.Outputs["changed"])
	}
}

func TestBranchEvaluatorDirect(t *testing.T) {
	tests := []struct {
		condition string
		inputs    map[string]NodeOutputs
		want      bool
	}{
		{
			condition: "{{ index (index .Nodes \"a\") \"v\" }}",
			inputs:    map[string]NodeOutputs{"a": {"v": "true"}},
			want:      true,
		},
		{
			condition: "{{ index (index .Nodes \"a\") \"v\" }}",
			inputs:    map[string]NodeOutputs{"a": {"v": "false"}},
			want:      false,
		},
		{
			condition: "{{ index (index .Nodes \"a\") \"v\" }}",
			inputs:    map[string]NodeOutputs{"a": {"v": "TRUE"}},
			want:      true, // case-insensitive
		},
		{
			condition: "invalid template {{{",
			inputs:    map[string]NodeOutputs{},
			want:      false, // parse error → false
		},
		{
			condition: "",
			inputs:    nil,
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.condition, func(t *testing.T) {
			got := evaluateCondition(tt.condition, tt.inputs)
			if got != tt.want {
				t.Errorf("evaluateCondition(%q) = %v, want %v", tt.condition, got, tt.want)
			}
		})
	}
}

// #1083, fleet review: evaluateCondition is the SECOND template evaluator
// (branch nodes + edge When) — it must speak the same grammar as
// resolveTemplate. Before the shared evaluator, a documented-grammar
// condition failed to PARSE (bare identifier = undefined function) and
// parse errors map to false: a branch goes green with changed=false, a
// When edge silently does not traverse. Green node, wrong routing.
func TestEvaluateConditionDocumentedGrammar(t *testing.T) {
	inputs := map[string]NodeOutputs{
		"build": {"changed": "true", "artifact": "app.tar"},
	}
	if !evaluateCondition("{{ nodes.build.outputs.changed }}", inputs) {
		t.Error("documented-grammar condition must resolve true — a parse failure here silently routes wrong (#1083)")
	}
	if evaluateCondition("{{ nodes.build.outputs.changed == \"false\" }}", inputs) {
		t.Error("negated condition must be false")
	}
	if !evaluateCondition("{{ eq .Nodes.build.artifact \"app.tar\" }}", inputs) {
		t.Error("historic form must keep resolving in conditions")
	}
	if evaluateCondition("", inputs) {
		t.Error("empty condition stays false")
	}
	if evaluateCondition("{{ nodes.absent.outputs.changed }}", inputs) {
		t.Error("unknown node renders <no value>, which is not \"true\" — must stay false")
	}
}
