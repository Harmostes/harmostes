// Package graph implements the graph-native pipeline model: a directed graph
// of nodes (deterministic + non-deterministic) connected by edges. Each node
// type has a registered executor that runs it.
//
// The node executor registry is the bridge between the Pipeline CRD's graph
// model and the existing worker/agent infrastructure. A "plugin" node wraps
// worker.RunPlugin; a "gate" node wraps worker.GatePlugin; an "agent" node
// wraps agent.Task; a "branch" node evaluates a template condition.
//
// New node types (dapr-state, vela-app, flux-reconcile, http-call,
// human-gate) are added by implementing NodeExecutor and calling
// Registry.Register.
package graph

import (
	"context"
	"fmt"
	"os"
	"sort"

	"github.com/Harmostes/harmostes/internal/knowledge/store"
	"github.com/Harmostes/harmostes/internal/ops"
	"github.com/Harmostes/harmostes/internal/timeline"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/agent"
	"github.com/Harmostes/harmostes/internal/dapr"
	"github.com/Harmostes/harmostes/internal/worker"
)

// NodeStatus is the outcome of executing a node.
type NodeStatus string

const (
	// StatusGreen means the node succeeded (gate passed, plugin exited 0,
	// agent gate green, branch evaluated truthy).
	StatusGreen NodeStatus = "green"
	// StatusFailed means the node failed (gate rejected, plugin non-zero exit,
	// agent gate red after maxFixes).
	StatusFailed NodeStatus = "failed"
	// StatusSkipped means the node was not executed (condition was false).
	StatusSkipped NodeStatus = "skipped"
)

// Execution Class — the native way a Node is executed by Harmostes (ADR-0002).
// The kernel can enforce class-specific invariants (e.g. a Kubernetes API Node
// may not exec into pods; that belongs to a Workload Node).
const (
	// ExecutionClassWorkload: runs as Kubernetes compute (Job/Pod). For code,
	// tools, agents, builds, scripts, and imperative remote execution.
	ExecutionClassWorkload = "workload"
	// ExecutionClassKubernetesAPI: executed directly by the kernel against the
	// Kubernetes API, limited to Declarative Cluster Intent (apply/patch/delete,
	// owner refs, labels, scale, wait on conditions, read status). May NOT exec
	// into pods or perform imperative remote command execution.
	ExecutionClassKubernetesAPI = "kubernetes-api"
	// ExecutionClassPureOrchestration: no external execution; only routing,
	// policy, and state transitions (branch, retry, gate routing, Dapr state/ops).
	ExecutionClassPureOrchestration = "pure-orchestration"
)

// NodeEnv is the execution context passed to every node executor. It carries
// enough state for executors to do their work without a direct k8s dependency.
type NodeEnv struct {
	Workflow       string                 // pipeline/workflow name
	RunID          string                 // workflow run/job name (for session keys)
	Namespace      string                 // k8s namespace
	Workdir        string                 // shared working directory
	Source         string                 // resolved source ref/revision
	SourceURL      string                 // upstream source URL
	SourceBranch   string                 // upstream source branch
	SourceLanguage string                 // source language hint (go, zig, …)
	WorkspaceDir   string                 // fetched workspace repo path
	Shadow         string                 // push target branch (parallel/dry-run)
	State          string                 // Dapr state key prefix
	ExtraEnv       []string               // extra env vars for plugin subprocesses
	Attempt        string                 // Implementation Attempt CR name (HARMOSTES_ATTEMPT): store lineage is attempt-scoped (ADR-0028 §6)
	Inputs         map[string]NodeOutputs // upstream node outputs: nodeID → outputs
}

// NodeOutputs holds the outputs of a single node, available to downstream nodes
// via template expressions — the documented {{ nodes.<id>.outputs.<name> }}
// form and the historic {{ .Nodes.<id>.<output> }} form resolve identically
// (#1083) in every kernel evaluator: config strings and branch/When conditions
// alike.
type NodeOutputs map[string]any

// NodeResult is what a NodeExecutor returns after running a node.
type NodeResult struct {
	Status   NodeStatus  // green | failed | skipped
	Outputs  NodeOutputs // this node's outputs (available to downstream nodes)
	Feedback string      // human-readable feedback (gate stderr, error msg, etc.)

	// Envelope is the executor-provided enrichment of the universal Node
	// Result Envelope (ADR-0004): reference-backed claims, artifacts, evidence
	// references, node-specific payload, and a summary. Optional — the kernel
	// synthesizes a baseline envelope for every node regardless; when present,
	// these fields are merged on top of the kernel-stamped authoritative fields
	// (NodeID, RunID, Status, Provenance, ProducedAt).
	Envelope *v1alpha1.NodeResultEnvelope

	// Transient marks a failure the executor classified retryable (plugin
	// exit 75 EX_TEMPFAIL / 69 EX_UNAVAILABLE). The graph executor consults
	// it against the node's retry policy; the flag itself never persists —
	// the envelope's Attempt count is the durable trace.
	Transient bool

	// Attempt is the 1-based attempt this result came from (>1 on retries).
	Attempt int
}

// NodeExecutor executes a single node in the pipeline graph. Each node type
// (plugin, agent, gate, branch, ...) has exactly one registered executor.
type NodeExecutor interface {
	// Execute runs the node and returns its result.
	Execute(ctx context.Context, node v1alpha1.NodeSpec, env NodeEnv) (NodeResult, error)

	// Type returns the node type this executor handles (e.g. "plugin").
	Type() string

	// Deterministic returns true if the node never calls an LLM. Used by the
	// graph executor for optimization (deterministic subgraphs can be run in
	// deterministic-only mode).
	Deterministic() bool

	// ExecutionClass returns the ADR-0002 Execution Class (workload,
	// kubernetes-api, pure-orchestration). The kernel can enforce
	// class-specific invariants based on this.
	ExecutionClass() string
}

// Registry maps node type strings to NodeExecutor implementations. It is the
// central catalog the graph executor consults to dispatch each node.
type Registry struct {
	executors map[string]NodeExecutor
}

// NewRegistry returns an empty node executor registry.
func NewRegistry() *Registry {
	return &Registry{executors: make(map[string]NodeExecutor)}
}

// Register adds (or replaces) the executor for a node type. The executor's
// Type() method must match the nodeType argument.
func (r *Registry) Register(exec NodeExecutor) {
	r.executors[exec.Type()] = exec
}

// Get returns the executor for the given node type, or an error if unregistered.
func (r *Registry) Get(nodeType string) (NodeExecutor, error) {
	exec, ok := r.executors[nodeType]
	if !ok {
		return nil, fmt.Errorf("graph: no executor registered for node type %q (registered: %s)", nodeType, r.Types())
	}
	return exec, nil
}

// Types returns all registered node types, sorted alphabetically.
func (r *Registry) Types() []string {
	types := make([]string, 0, len(r.executors))
	for t := range r.executors {
		types = append(types, t)
	}
	sort.Strings(types)
	return types
}

// Has reports whether a node type is registered.
func (r *Registry) Has(nodeType string) bool {
	_, ok := r.executors[nodeType]
	return ok
}

// Dependencies bundles the external infrastructure that default executors need.
// This is the single injection point — callers construct one Dependencies value
// and pass it to NewDefaultRegistry.
type Dependencies struct {
	PluginResolver worker.PluginResolver // resolves plugin refs to commands
	AgentRunner    AgentRunner           // runs the agent task→gate loop
	TaskResolver   TaskResolver          // resolves task templates (ConfigMap keys, etc.)
	DaprClient     dapr.Client           // Dapr sidecar client (state + pub/sub). Optional — nil-safe.
	StateStore     string                // Dapr state store component name (for agent usage persistence).
	KubeClient     KubeClient            // k8s API client for deployment nodes (vela-app, flux-reconcile). Optional — nil-safe.
	// KnowledgeStores opens a Knowledge Scope's store handle (ADR-0028).
	// Per-call open/close — no cache: the executor closes the handle at
	// node exit. Nil (HARMOSTES_KNOWLEDGE_DIR unset) means knowledge nodes
	// are disabled in this process; executing one fails loudly.
	KnowledgeStores KnowledgeStoreOpener // optional — nil-safe.

	// GraphQuery runs one pinned code-graph op through ops.Core.GraphQuery —
	// THE read surface (ADR-0024/ADR-0028): the gate executors (codegraph-
	// validate) read the graph through it, never around it. Nil when
	// HARMOSTES_KNOWLEDGE_DIR is unset; executing a gate fails loudly.
	GraphQuery GraphQueryFunc // optional — nil-safe.

	// Session capture (Phase 1): when non-nil, the agent executor injects these
	// into agent.Task so the session transcript (prompts, tools, responses,
	// gate outcomes) is written to Dapr state + published via pub/sub.
	SessionWriter agent.SessionWriter // optional
	ToolPublisher agent.ToolPublisher // optional
	SessionMeta   agent.SessionMeta   // identity metadata

	// TurnPublisher observes each completed agent turn as it lands (immediate,
	// not gate-lagged): the worker stamps the Attempt's live Progress window
	// and emits the timeline turn event from here.
	TurnPublisher agent.TurnPublisher // optional

	// Timeline (evidence layer of the Canonical Orchestration History): when
	// non-nil, node boundary events and plugin output tails are appended per
	// run. Nil-safe — consumers without Dapr skip evidence silently.
	Timeline timeline.Writer `json:"-"` // optional
}

// AgentRunner runs the agent task→gate→feedback loop. This mirrors
// worker.AgentRunner so the graph package can wrap the existing RPC
// implementation without importing it directly (avoids a worker→graph cycle
// when the worker later compiles graphs).
type AgentRunner interface {
	Run(ctx context.Context, task string, gate agent.Gate, maxFixes int, log agent.Logger, opts ...agent.TaskOption) (agent.Result, error)
}

// TaskResolver yields the agent's task text from a template reference.
type TaskResolver interface {
	Get(ctx context.Context, ref string) (string, error)
}

// GraphQueryFunc is the one pinned graph-read entry point the gate nodes
// call (ops.Core.GraphQuery's signature). A seam so graph executor tests
// drive a real ops.Core over their temp store and the worker wires the same
// function the CLI and MCP serve.
type GraphQueryFunc func(ctx context.Context, in ops.GraphQueryInput) (*ops.GraphQueryResult, error)

// KnowledgeStoreOpener opens the ScopeStore handle for one Knowledge Scope
// (ADR-0028). The knowledge executors open at Execute start and close on
// exit; the opener is the single seam tests substitute a real store with a
// different root through.
type KnowledgeStoreOpener func(ctx context.Context, scope string) (*store.ScopeStore, error)

// KnowledgeDirOpener returns an opener that keeps every scope's SQLite
// file under dir (the PVC mount, HARMOSTES_KNOWLEDGE_DIR). A nil opener
// when dir is empty: knowledge nodes are disabled — executing one fails
// with the operator instruction instead of scribbling into a temp dir.
func KnowledgeDirOpener(dir string) KnowledgeStoreOpener {
	if dir == "" {
		return nil
	}
	return func(ctx context.Context, scope string) (*store.ScopeStore, error) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("knowledge dir %s: %w", dir, err)
		}
		return store.Open(ctx, dir, scope)
	}
}

// NewDefaultRegistry returns a registry pre-loaded with the four core node
// executors: plugin, gate, agent, branch. Additional node types (dapr-state,
// vela-app, flux-reconcile, http-call, human-gate) are added incrementally
// in subsequent phases by calling Register on the returned registry.
func NewDefaultRegistry(deps Dependencies) *Registry {
	r := NewRegistry()
	pluginExec := NewPluginExecutor(deps.PluginResolver)
	pluginExec.tl = deps.Timeline
	r.Register(pluginExec)
	r.Register(NewGateExecutor(deps.PluginResolver))
	agentExec := NewAgentExecutor(deps.AgentRunner, deps.TaskResolver, deps.PluginResolver, deps.DaprClient, deps.StateStore)
	agentExec.sessionWr = deps.SessionWriter
	agentExec.toolPub = deps.ToolPublisher
	agentExec.turnPub = deps.TurnPublisher
	agentExec.sessionMeta = deps.SessionMeta
	r.Register(agentExec)
	r.Register(NewBranchExecutor())
	// Dapr node types (G3) — nil-safe: return error if executed without a client.
	r.Register(NewStateGetExecutor(deps.DaprClient))
	r.Register(NewStateSetExecutor(deps.DaprClient))
	r.Register(NewPublishExecutor(deps.DaprClient))
	// Deployment node types (G6) — nil-safe: return error if executed without a client.
	r.Register(NewVelaAppExecutor(deps.KubeClient))
	r.Register(NewFluxReconcileExecutor(deps.KubeClient))
	// Knowledge node types (KS-2, ADR-0028) — nil-safe: return error if
	// executed without an opener (knowledge nodes disabled).
	r.Register(NewKnowledgeWriteExecutor(deps.KnowledgeStores, deps.KubeClient))
	r.Register(NewKnowledgeReadExecutor(deps.KnowledgeStores))
	// Code-graph node type (KS-6, ADR-0028 §4) — nil-safe like the
	// knowledge nodes; also refuses loudly when the vendored enola binary
	// is absent (non-worker image).
	r.Register(NewCodeGraphExecutor(deps.KnowledgeStores))
	// Wiki-maintenance node types (KS item 10, ADR-0028 §3) — nil-safe like
	// the code-graph executor.
	r.Register(NewWikiImportExecutor(deps.KnowledgeStores))
	r.Register(NewStoreValidateExecutor(deps.KnowledgeStores))
	// Code-graph import gate (follow-up to #1134): cycles over the imported
	// scope through ops.Core.GraphQuery — nil query func fails loudly.
	r.Register(NewCodeGraphValidateExecutor(deps.GraphQuery))
	return r
}
