// Package v1alpha1 — Graph types for the graph-native workflow model (ADR-0001).
//
// These types define the directed graph structure used by spec.graph on the
// Workflow CRD. Nodes are typed units of work; edges connect them with
// optional conditions. The graph executor (internal/graph) walks this
// structure at runtime.
//
// Historically these lived in pipeline_types.go alongside the Pipeline CRD.
// The Pipeline CRD has been removed (superseded by Workflow.spec.graph);
// these graph types survive because the Workflow CRD embeds them directly.
package v1alpha1

import "encoding/json"

// GraphSpec is the directed graph: nodes + edges.
type GraphSpec struct {
	Nodes []NodeSpec `json:"nodes"`
	Edges []EdgeSpec `json:"edges,omitempty"`
}

// NodeSpec defines one node in the workflow graph.
type NodeSpec struct {
	// ID is the unique identifier for this node within the graph.
	// Used by edges to reference this node.
	ID string `json:"id"`

	// Type is the node type (determines the executor):
	// plugin | agent | gate | branch | dapr-state-get | dapr-state-set |
	// dapr-publish | vela-app | flux-reconcile | http-call | human-gate |
	// knowledge-write | knowledge-read | codegraph | wiki-import |
	// store-validate | codegraph-validate | external
	//
	// "external" nodes are NEVER executed: they declare out-of-band systems
	// that participate in the workflow outside the kernel (async agents,
	// CI pipelines, the upstream itself). The map renders them (conceptual
	// topology); edges to/from them are display-only routing annotations.
	Type string `json:"type"`

	// Label is an optional human-readable display label for the map/canvas.
	// Falls back to ID when empty.
	//+optional
	Label string `json:"label,omitempty"`

	// Config is type-specific node configuration (raw JSON).
	// Validated by the node type's executor before execution.
	//+optional
	Config json.RawMessage `json:"config,omitempty"`

	// Outputs declares the output names this node produces.
	// Downstream nodes reference these via template expressions —
	// the documented form:
	//   {{ nodes.<id>.outputs.<name> }}
	// or the historic form (identical resolution, #1083):
	//   {{ .Nodes.<id>.<output> }}
	//+optional
	Outputs []string `json:"outputs,omitempty"`

	// When is an optional condition that must evaluate truthy for this
	// node to execute. Uses template expressions (Jinja2-style).
	//+optional
	When string `json:"when,omitempty"`

	// Timeout is the maximum duration this node is allowed to run before being
	// killed (circuit breaker) — the node's INTERNAL budget, enforced inside
	// the run. It is not the Job's wall clock: the wall is the workflow's
	// reviewReady.runBound (default OneShotRunBound), and a node timeout
	// larger than the wall is an authoring error the wall enforces (#348).
	// Format is a Go duration string: "30s", "5m",
	// "1h". Empty means no timeout (inherits the pipeline's overall deadline).
	//+optional
	Timeout string `json:"timeout,omitempty"`

	// Requires declares the Surface Capabilities this node needs against
	// declared External System Bindings (ADR-0003). The kernel enforces, before
	// execution, that each named binding exists and grants the requested
	// capability. Binding presence != blanket access.
	//+optional
	Requires []CapabilityRequirement `json:"requires,omitempty"`

	// Background marks this node as SIDE WORK (#668, pi-durable lesson 3):
	// its failure is recorded (envelope, lifecycle, dead-letter) but never
	// fails the run — the run's outcome is decided by foreground nodes
	// alone, and the node re-runs on the next workflow run. A background
	// node must be a LEAF (no outgoing edges): nothing may depend on side
	// work. Authoring error otherwise, rejected before execution.
	//+optional
	Background *bool `json:"background,omitempty"`

	// Retry is the transient-fault retry policy for this node (ADR-0012 §9).
	// A failed node is retried ONLY when its executor classified the failure
	// transient — for plugin nodes, exit code 75 (EX_TEMPFAIL) or 69
	// (EX_UNAVAILABLE). Node timeouts and executor errors are terminal, as
	// are all non-transient failures. Empty means no retry: the failure goes
	// straight into the graph's when:failed routing.
	//+optional
	Retry *RetryPolicy `json:"retry,omitempty"`
}

// Node types added by KS-2 (ADR-0028): the Knowledge System's graph
// vocabulary. One mutation per knowledge-write node (the op enum lives in
// its config, following vela-app's action pattern); knowledge-read is the
// scope's read surface. Both execute inside internal/knowledge/store —
// the kernel-embedded, attempt-scoped machine knowledge layer.
const (
	// NodeTypeKnowledgeWrite mutates one Knowledge Scope: upsert-entity,
	// upsert-relation, add-fact, or retract-by-source. Every mutation
	// carries Provenance (attempt+node+input SHA) and lands in the
	// Implementation Attempt's evidence chain as Knowledge References.
	NodeTypeKnowledgeWrite = "knowledge-write"
	// NodeTypeKnowledgeRead queries one Knowledge Scope: search, entity,
	// or stats. A read produces no evidence — it is not a mutation.
	NodeTypeKnowledgeRead = "knowledge-read"
	// NodeTypeCodeGraph runs the vendored enola binary against a checked-out
	// source dir and imports the receipt-verified snapshot into a
	// per-(repo,SHA) Knowledge Scope (KS-6, ADR-0028 §4). Deterministic:
	// same tree, same graph, same scope.
	NodeTypeCodeGraph = "codegraph"
	// NodeTypeWikiImport parses a checked-out wiki repo deterministically
	// (file → entity, wikilink/See-Also → edge, frontmatter → attributes,
	// catalog → catalog) and imports it into the repo's wiki scope
	// (KS item 10, ADR-0028 §3). Deterministic: same checkout, same
	// snapshot, same digest.
	NodeTypeWikiImport = "wiki-import"
	// NodeTypeStoreValidate is the graph-grounded wiki gate: it parses the
	// same checkout and verifies the scope's graph against it — dead links,
	// orphans, uncatalogued pages, ontology fit, store consistency. A
	// violation is a RED node with the findings as feedback (the gate
	// contract), not a system error.
	NodeTypeStoreValidate = "store-validate"
	// NodeTypeCodeGraphValidate is the code-graph import gate (follow-up to
	// #1134): it runs the deterministic `cycles` op over the scope a
	// codegraph node imported. A finding is a RED node with the findings as
	// feedback (the gate contract), not a system error; a read produces no
	// claims and no evidence references.
	NodeTypeCodeGraphValidate = "codegraph-validate"
)

// GraphHasKnowledgeNodes reports whether the graph declares at least one
// knowledge node. The Attempt labeler consumes it: the
// harmostes.dev/knowledge label is stamped once at Attempt create when the
// resolved graph touches the machine knowledge layer. Nil-safe — a nil
// graph declares nothing.
func GraphHasKnowledgeNodes(g *GraphSpec) bool {
	if g == nil {
		return false
	}
	for i := range g.Nodes {
		switch g.Nodes[i].Type {
		case NodeTypeKnowledgeWrite, NodeTypeKnowledgeRead, NodeTypeCodeGraph,
			NodeTypeWikiImport, NodeTypeStoreValidate, NodeTypeCodeGraphValidate:
			return true
		}
	}
	return false
}

// IsBackground reports whether this node is side work (#668): its
// failure is recorded but never fatal to the run. The single predicate
// every run-outcome site consumes — a new failure path cannot forget
// the class by branching on the raw field.
func (n NodeSpec) IsBackground() bool { return n.Background != nil && *n.Background }

// RetryPolicy bounds the in-run retry of a transient node failure.
// Backoff doubles from InitialDelay up to MaxDelay. Budgets are
// seconds-capped on purpose: long waits belong to the cross-run re-arm
// (claims, schedules), not to a sleeping pod holding its claim slot.
type RetryPolicy struct {
	// MaxAttempts is the TOTAL number of execution attempts, including the
	// first. 1 (the default when absent) means no retry. Hard-capped at 5.
	//+kubebuilder:validation:Minimum=1
	//+kubebuilder:validation:Maximum=5
	MaxAttempts int `json:"maxAttempts,omitempty"`

	// InitialDelay is the backoff before the first retry. Go duration
	// string ("2s", "500ms"); default "5s".
	//+optional
	InitialDelay string `json:"initialDelay,omitempty"`

	// MaxDelay caps backoff growth. Go duration string; default "1m".
	//+optional
	MaxDelay string `json:"maxDelay,omitempty"`
}

// EdgeSpec defines a directed edge between two nodes.
type EdgeSpec struct {
	// From is the source node ID.
	From string `json:"from"`

	// To is the target node ID.
	To string `json:"to"`

	// When is the condition for traversing this edge:
	//   green     — previous gate/branch output was green/true
	//   failed    — previous gate/branch output was failed/false
	//   changed   — previous branch output was changed=true
	//   unchanged — previous branch output was changed=false
	//   {{ expr }} — template expression evaluating to truthy
	// Empty means always traverse (sequential).
	//+optional
	When string `json:"when,omitempty"`

	// MaxRetries limits how many times a loop-back edge can be traversed.
	// Used for gate feedback loops: agent → gate → [failed] → agent.
	// 0 means no limit (use with caution).
	//+optional
	MaxRetries int `json:"maxRetries,omitempty"`
}
