package graph

import (
	"context"
	"fmt"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/observability"
	"github.com/Harmostes/harmostes/internal/ops"
)

// codegraph-validate (follow-up to #1134 — the code-graph import gate)
// ---------------------------------------------------------------------------

// CodeGraphValidateConfig configures a "codegraph-validate" node: the
// deterministic gate that runs the `cycles` op over the scope an earlier
// codegraph node imported. It is a READ through ops.Core.GraphQuery — the
// one surface every graph read goes through — so it carries no claims and
// no evidence references (a read is not evidence).
//
// Node semantics follow the gate contract (#1134):
//   - findings (one or more cycles) are a RED node with the findings as
//     feedback, NOT a system error;
//   - an op refusal (missing/unpinned revision, no store opener) is a
//     system error and fails loudly;
//   - the gate is deterministic: same scope, same verdict.
type CodeGraphValidateConfig struct {
	// Repo is the canonical repo identity the scope belongs to (the scope
	// slug's weight) — template-resolved like every node config string.
	Repo string `json:"repo"`
	// SHA is the revision pin (full commit or ≥7-hex prefix — the ops
	// graphPin contract). Template it from the codegraph node's
	// `revision` output so the gate checks the graph this run imported.
	SHA string `json:"sha"`
}

// CodeGraphValidateExecutor runs a "codegraph-validate" node.
type CodeGraphValidateExecutor struct {
	query GraphQueryFunc
}

// NewCodeGraphValidateExecutor creates the executor. A nil query func
// (HARMOSTES_KNOWLEDGE_DIR unset) fails loudly, same contract as the
// knowledge-store nodes.
func NewCodeGraphValidateExecutor(query GraphQueryFunc) *CodeGraphValidateExecutor {
	return &CodeGraphValidateExecutor{query: query}
}

func (e *CodeGraphValidateExecutor) Type() string {
	return v1alpha1.NodeTypeCodeGraphValidate
}
func (e *CodeGraphValidateExecutor) Deterministic() bool    { return true }
func (e *CodeGraphValidateExecutor) ExecutionClass() string { return ExecutionClassWorkload }

// codegraphValidateFeedbackCap bounds how many cycles the gate lists in its
// feedback; the outputs carry the total count, the feedback names the first
// N and says how many more there are (store-validate's contract).
const codegraphValidateFeedbackCap = 25

func (e *CodeGraphValidateExecutor) Execute(ctx context.Context, node v1alpha1.NodeSpec, env NodeEnv) (NodeResult, error) {
	ctx, span := observability.Tracer().Start(ctx, "graph.node.codegraph-validate")
	defer span.End()
	span.SetAttributes(attribute.String("harmostes.node.id", node.ID))

	if e.query == nil {
		return errKnowledgeUnavailable(span)
	}

	cfg, err := parseConfigStrict[CodeGraphValidateConfig](node.Config)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	repo := resolveTemplate(cfg.Repo, env.Inputs)
	sha := resolveTemplate(cfg.SHA, env.Inputs)
	if repo == "" || sha == "" {
		err := fmt.Errorf("codegraph-validate config must resolve repo and sha (got repo=%q sha=%q) — the codegraph node's outputs wire them", repo, sha)
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	res, err := e.query(ctx, ops.GraphQueryInput{
		Repo: repo,
		SHA:  sha,
		Op:   ops.GraphOpCycles,
	})
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "codegraph-validate: " + err.Error()}, fmt.Errorf("codegraph-validate: %w", err)
	}

	green := len(res.Cycles) == 0
	status := StatusFailed
	if green {
		status = StatusGreen
	}
	span.SetAttributes(
		attribute.String("harmostes.codegraphvalidate.scope", res.Scope),
		attribute.Bool("harmostes.codegraphvalidate.green", green),
		attribute.Int("harmostes.codegraphvalidate.cycles", len(res.Cycles)),
	)

	cycleEntities := 0
	for _, c := range res.Cycles {
		cycleEntities += len(c.Entities)
	}

	outputs := NodeOutputs{
		"scope":    res.Scope,
		"revision": res.Revision,
		"green":    fmt.Sprintf("%t", green),
		"cycles":   fmt.Sprintf("%d", len(res.Cycles)),
		"entities": fmt.Sprintf("%d", cycleEntities),
	}
	if res.Note != "" {
		outputs["note"] = res.Note
	}

	display := res.Revision
	if len(display) > 12 {
		display = display[:12]
	}
	var fb strings.Builder
	fmt.Fprintf(&fb, "codegraph-validate: %s@%s (%s): %d cycle(s)", repo, display, res.Scope, len(res.Cycles))
	if res.Note != "" {
		fmt.Fprintf(&fb, " — %s", res.Note)
	} else if !green {
		limit := len(res.Cycles)
		if limit > codegraphValidateFeedbackCap {
			limit = codegraphValidateFeedbackCap
		}
		for i := 0; i < limit; i++ {
			fmt.Fprintf(&fb, "\n  - cycle %d (%d entities): %s", i+1, len(res.Cycles[i].Entities), formatCycleEntities(res.Cycles[i].Entities))
		}
		if len(res.Cycles) > limit {
			fmt.Fprintf(&fb, "\n  … and %d more", len(res.Cycles)-limit)
		}
	}

	return NodeResult{
		Status:   status,
		Outputs:  outputs,
		Feedback: fb.String(),
	}, nil
}

// formatCycleEntities renders one strongly connected component as a stable
// list of human-readable members (the entities arrive sorted by id): name
// (kind, file:line) — the content-hash id is the fallback when a fixture
// has no name, so a finding is always locatable.
func formatCycleEntities(ents []ops.GraphEntity) string {
	parts := make([]string, 0, len(ents))
	for _, e := range ents {
		label := e.Name
		if label == "" {
			label = e.ID
		}
		meta := make([]string, 0, 2)
		if e.Kind != "" {
			meta = append(meta, e.Kind)
		}
		if e.File != "" {
			loc := e.File
			if e.Line > 0 {
				loc = fmt.Sprintf("%s:%d", e.File, e.Line)
			}
			meta = append(meta, loc)
		}
		if len(meta) > 0 {
			label = fmt.Sprintf("%s (%s)", label, strings.Join(meta, ", "))
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}
