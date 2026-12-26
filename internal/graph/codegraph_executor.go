package graph

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/observability"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// CodeGraphConfig configures a "codegraph" node (KS-6, ADR-0028 §4): run the
// vendored enola binary against a checked-out source dir and import the
// verified snapshot into a per-(repo,SHA) Knowledge Scope. Deterministic —
// same tree, same graph, same scope — so re-import is upsert, not append.
//
// Every string field is template-resolved against env.Inputs (both grammar
// forms; #1083).
type CodeGraphConfig struct {
	// Repo is the canonical repo identity the snapshot represents (the
	// scope slug's weight: codegraph-<slug>-<sha12>).
	Repo string `json:"repo"`
	// Dir is the checked-out source dir enola indexes (usually the
	// prepare node's clone output).
	Dir string `json:"dir"`
	// Out is the snapshot dir enola writes via --out. Empty → the repo
	// dir's documented default (<dir>/.enola). Explicit is better for
	// cluster runs: enola auto-detects a folder of ≥2 repos and links
	// them; without --out the linked graph lands in enola's cluster
	// default instead of a caller-known place.
	Out string `json:"out,omitempty"`
}

// CodeGraphExecutor runs a "codegraph" node: enola --generate <dir> --out
// <out>, then the receipt-verified import. The node CLAIMS "snapshot X
// imported into scope S"; the deterministic validation is enola's own
// receipt contract (format_version gate + facts hash), enforced inside
// LoadSnapshotDir/Import — the node cannot claim an import the receipt
// refuses. An empty snapshot is a refusal, not a green node over a vacuum.
type CodeGraphExecutor struct {
	open KnowledgeStoreOpener
}

// NewCodeGraphExecutor creates the executor. The opener is nil-safe: nil
// (HARMOSTES_KNOWLEDGE_DIR unset) fails execution with the operator
// instruction, exactly like the knowledge executors.
func NewCodeGraphExecutor(open KnowledgeStoreOpener) *CodeGraphExecutor {
	return &CodeGraphExecutor{open: open}
}

func (e *CodeGraphExecutor) Type() string           { return v1alpha1.NodeTypeCodeGraph }
func (e *CodeGraphExecutor) Deterministic() bool    { return true }
func (e *CodeGraphExecutor) ExecutionClass() string { return ExecutionClassWorkload }

func (e *CodeGraphExecutor) Execute(ctx context.Context, node v1alpha1.NodeSpec, env NodeEnv) (NodeResult, error) {
	ctx, span := observability.Tracer().Start(ctx, "graph.node.codegraph")
	defer span.End()
	span.SetAttributes(attribute.String("harmostes.node.id", node.ID))

	if e.open == nil {
		return errKnowledgeUnavailable(span)
	}

	cfg, err := parseConfigStrict[CodeGraphConfig](node.Config)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	if env.Attempt == "" {
		err := errors.New("codegraph requires an Implementation Attempt (HARMOSTES_ATTEMPT unset): store lineage is attempt-scoped (ADR-0028 §6)")
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	// Resolve every declared string against upstream outputs FIRST, then
	// validate the resolved shape once — templates cannot hide a missing
	// field from validation (same ordering as knowledge-write).
	dir := resolveTemplate(cfg.Dir, env.Inputs)
	out := resolveTemplate(cfg.Out, env.Inputs)
	repo := resolveTemplate(cfg.Repo, env.Inputs)
	if dir == "" || repo == "" {
		err := fmt.Errorf("codegraph config must resolve repo and dir (got repo=%q dir=%q) — the prepare node's outputs wire them", repo, dir)
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}
	if out == "" {
		out = codegraph.SnapshotDir(dir)
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(env.Workdir, out)
	}

	bin, err := exec.LookPath(codegraph.BinaryName)
	if err != nil {
		err := fmt.Errorf("codegraph: %s not on PATH — the worker image vendors it (Dockerfile.worker); this node cannot run elsewhere", codegraph.BinaryName)
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	if _, err := os.Stat(dir); err != nil {
		err := fmt.Errorf("codegraph: source dir %s does not exist — the prepare node's clone must run first", dir)
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	// Enumerated env, never inherited (the worker's agent-env boundary):
	// PATH so the binary resolves, HOME pointed AT the snapshot dir so any
	// enola-side state (cluster history pointers) stays attempt-local
	// instead of scribbling into the worker image's $HOME.
	envs := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + out,
	}

	snapshotDir, err := codegraph.Generate(ctx, bin, dir, out, envs)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "codegraph: " + err.Error()}, fmt.Errorf("codegraph: %w", err)
	}

	snap, err := codegraph.LoadSnapshotDir(snapshotDir)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "codegraph: " + err.Error()}, fmt.Errorf("codegraph: %w", err)
	}

	// Identity is revision-scoped (the scope slug's other half): a
	// snapshot with no git commit has NO identity — shaShort would fold
	// every commit-less snapshot of the repo into one "nosha" scope and
	// the upsert import would merge their facts into a single corrupt
	// graph, silently. Refuse here, next to the receipt gates.
	if snap.Receipt.Git.Commit == "" {
		err := fmt.Errorf("codegraph: receipt carries no git commit — identity is revision-scoped, refusing a snapshot with no identity (non-git source dir?)")
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	scope := codegraph.ScopeFor(repo, snap.Receipt.Git.Commit)
	span.SetAttributes(
		attribute.String("harmostes.codegraph.scope", scope),
		attribute.String("harmostes.codegraph.revision", snap.Receipt.Git.Commit),
	)

	st, err := e.open(ctx, scope)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "codegraph: " + err.Error()}, fmt.Errorf("codegraph: %w", err)
	}
	defer func() { _ = st.Close() }()

	stats, err := codegraph.Import(ctx, st, snap, model.Provenance{
		Attempt: env.Attempt,
		Node:    node.ID,
	}, repo) // RESOLVED — the stamp is the unfolded identity the scope folds; the raw template text is not an identity (KS-8 review round 2)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "codegraph: " + err.Error()}, fmt.Errorf("codegraph: %w", err)
	}

	// An empty graph is a refusal, not a success: a snapshot that claims a
	// repo but extracts zero entities means the indexer saw nothing —
	// surface that loudly rather than minting a green node over a vacuum.
	if stats.Entities == 0 {
		err := fmt.Errorf("codegraph: snapshot for %s@%s imported 0 entities — refusing (an empty graph is a failure, not a fact)", repo, shortSHA(snap.Receipt.Git.Commit))
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	// ParseErrors are SURFACED, never a rejection (the receipt contract:
	// signals, not thresholds) — surfaced means the node boundary, not
	// just the Stats struct: downstream when:-routing or a guard node can
	// treat a high count as a signal. The Feedback names it too, so a
	// green node with a partial parse is visible in the timeline.
	// pending: parked edges the scope holds after this import (edges whose
	// target lives in another scope) — distinct from outOfSnapshot, which
	// is how many THIS snapshot parked.
	// promoted: parked edges this import landed as real relations. Current
	// codegraph scopes are per-SHA/immutable (a re-import is the same
	// snapshot → same present set), so it is 0 in production today; the
	// output stays for writers that land a second snapshot into one scope
	// (#1156). promoted=0 is not evidence that nothing was promotable.
	pendingTotal, perr := st.PendingRelationCount(ctx)
	if perr != nil {
		err := fmt.Errorf("codegraph: pending relation count: %w", perr)
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "codegraph: " + err.Error()}, err
	}
	outputs := NodeOutputs{
		"scope":         scope,
		"revision":      snap.Receipt.Git.Commit,
		"factsSHA":      snap.FactsSHA,
		"entities":      fmt.Sprintf("%d", stats.Entities),
		"relations":     fmt.Sprintf("%d", stats.Relations),
		"routes":        fmt.Sprintf("%d", stats.MatchedRoutes),
		"skipped":       fmt.Sprintf("%d", stats.SkippedNoTarget),
		"outOfSnapshot": fmt.Sprintf("%d", stats.SkippedOutOfSnapshot),
		"pending":       fmt.Sprintf("%d", pendingTotal),
		"promoted":      fmt.Sprintf("%d", stats.Promoted),
		"parseErrors":   fmt.Sprintf("%d", stats.ParseErrors),
	}
	feedback := fmt.Sprintf("codegraph: %s@%s → %s (%d entities, %d relations, %d routes)",
		repo, shortSHA(snap.Receipt.Git.Commit), scope, stats.Entities, stats.Relations, stats.MatchedRoutes)
	if stats.SkippedOutOfSnapshot > 0 {
		feedback += fmt.Sprintf(" [%d out-of-snapshot edges parked]", stats.SkippedOutOfSnapshot)
	}
	if stats.Promoted > 0 {
		feedback += fmt.Sprintf(" [%d parked edges promoted]", stats.Promoted)
	}
	if stats.ParseErrors > 0 {
		feedback += fmt.Sprintf(" [%d parse errors surfaced]", stats.ParseErrors)
	}
	return NodeResult{
		Status:   StatusGreen,
		Outputs:  outputs,
		Feedback: feedback,
	}, nil
}

// shortSHA is display-only truncation for feedback strings.
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
