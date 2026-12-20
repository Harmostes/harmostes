package graph

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/wiki"
	"github.com/Harmostes/harmostes/internal/observability"
)

// ---------------------------------------------------------------------------
// wiki-import (KS item 10, ADR-0028 §3)
// ---------------------------------------------------------------------------

// WikiImportConfig configures a "wiki-import" node: parse a checked-out
// wiki repo deterministically (file → entity, wikilink/See-Also → edge,
// frontmatter → attributes, catalog page → catalog) and write it into the
// repo's wiki scope. Deterministic — same checkout, same snapshot, same
// digest — so re-import is replace, not append.
//
// Every string field is template-resolved against env.Inputs (both grammar
// forms; #1083).
type WikiImportConfig struct {
	// Repo is the canonical identity of the wiki repo (e.g.
	// Harmostes/harmostes.wiki): the scope is wiki-<slug(repo)> and the
	// unfolded identity is stamped on every row (the fold-collision guard).
	Repo string `json:"repo"`
	// Dir is the checked-out wiki dir to import (usually the clone node's
	// output).
	Dir string `json:"dir"`
	// Root optionally overrides the page root within the checkout. Empty →
	// auto: the llm-wiki layout's wiki/ subdir when present, else the
	// checkout root (flat GitHub-wiki layout).
	Root string `json:"root,omitempty"`
	// Revision is the checkout's git SHA (the clone node's output) —
	// recorded as Provenance.Revision. Optional: the content digest is the
	// importer's own InputSHA.
	Revision string `json:"revision,omitempty"`
}

// WikiImportExecutor runs a "wiki-import" node: parse the checkout, open
// the wiki scope, import the snapshot. The node CLAIMS "wiki W imported
// into scope S"; deterministic validation of the write is the store's own
// audit rows (MutationsFor) — the evidence references come from the store,
// never the executor's intent.
type WikiImportExecutor struct {
	open KnowledgeStoreOpener
}

// NewWikiImportExecutor creates the executor. The opener is nil-safe: nil
// (HARMOSTES_KNOWLEDGE_DIR unset) fails execution with the operator
// instruction.
func NewWikiImportExecutor(open KnowledgeStoreOpener) *WikiImportExecutor {
	return &WikiImportExecutor{open: open}
}

func (e *WikiImportExecutor) Type() string           { return v1alpha1.NodeTypeWikiImport }
func (e *WikiImportExecutor) Deterministic() bool    { return true }
func (e *WikiImportExecutor) ExecutionClass() string { return ExecutionClassWorkload }

func (e *WikiImportExecutor) Execute(ctx context.Context, node v1alpha1.NodeSpec, env NodeEnv) (NodeResult, error) {
	ctx, span := observability.Tracer().Start(ctx, "graph.node.wiki-import")
	defer span.End()
	span.SetAttributes(attribute.String("harmostes.node.id", node.ID))

	if e.open == nil {
		return errKnowledgeUnavailable(span)
	}

	cfg, err := parseConfigStrict[WikiImportConfig](node.Config)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}
	if env.Attempt == "" {
		err := errors.New("wiki-import requires an Implementation Attempt (HARMOSTES_ATTEMPT unset): store lineage is attempt-scoped (ADR-0028 §6)")
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	repo := resolveTemplate(cfg.Repo, env.Inputs)
	dir := resolveTemplate(cfg.Dir, env.Inputs)
	root := resolveTemplate(cfg.Root, env.Inputs)
	revision := resolveTemplate(cfg.Revision, env.Inputs)
	if repo == "" || dir == "" {
		err := fmt.Errorf("wiki-import config must resolve repo and dir (got repo=%q dir=%q) — the clone node's outputs wire them", repo, dir)
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(env.Workdir, dir)
	}
	if _, err := os.Stat(dir); err != nil {
		err := fmt.Errorf("wiki-import: checkout dir %s does not exist — the clone node must run first", dir)
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	snap, err := wiki.Parse(dir, root)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "wiki-import: " + err.Error()}, fmt.Errorf("wiki-import: %w", err)
	}

	scopeName := wiki.ScopeFor(repo)
	span.SetAttributes(
		attribute.String("harmostes.wiki.scope", scopeName),
		attribute.String("harmostes.wiki.repo", repo),
		attribute.Int("harmostes.wiki.pages", len(snap.Pages)),
	)

	st, err := e.open(ctx, scopeName)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "wiki-import: " + err.Error()}, fmt.Errorf("wiki-import: %w", err)
	}
	defer func() { _ = st.Close() }()

	prov := model.Provenance{
		Attempt:  env.Attempt,
		Node:     node.ID,
		InputSHA: snap.ContentSHA, // Import stamps the same digest on every row; MutationsFor selects on it
		Revision: revision,
		At:       time.Now().UTC(),
	}
	stats, err := wiki.Import(ctx, st, snap, prov, repo)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "wiki-import: " + err.Error()}, fmt.Errorf("wiki-import: %w", err)
	}

	// The store's OWN audit rows are the evidence — the same
	// (attempt, node, inputSHA) triple Import stamped. Import overwrote
	// prov.InputSHA with the snapshot digest; MutationsFor selects on it.
	rows, err := st.MutationsFor(ctx, prov)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "wiki-import: " + err.Error()}, fmt.Errorf("wiki-import: %w", err)
	}
	if len(rows) == 0 {
		err := fmt.Errorf("wiki-import: %s wrote no audit row", scopeName)
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}
	references := make([]v1alpha1.EvidenceReference, 0, len(rows))
	for _, r := range rows {
		references = append(references, v1alpha1.EvidenceReference{
			Binding:    scopeName,
			Kind:       v1alpha1.EvidenceKindKnowledgeMutation,
			Identifier: r.Kind + ":" + r.Ref,
		})
	}

	outputs := NodeOutputs{
		"scope":           scopeName,
		"repo":            repo,
		"revision":        revision,
		"inputSHA":        snap.ContentSHA,
		"pages":           fmt.Sprintf("%d", stats.Pages),
		"entities":        fmt.Sprintf("%d", stats.Entities),
		"relations":       fmt.Sprintf("%d", stats.Relations),
		"links":           fmt.Sprintf("%d", stats.Links),
		"seeAlso":         fmt.Sprintf("%d", stats.SeeAlso),
		"catalogues":      fmt.Sprintf("%d", stats.Catalogues),
		"deadLinks":       fmt.Sprintf("%d", stats.DeadLinks),
		"pruned":          fmt.Sprintf("%d", stats.Pruned),
		"removedEntities": fmt.Sprintf("%d", stats.RemovedEntities),
		"staleEntities":   fmt.Sprintf("%d", stats.StaleEntities),
	}
	feedback := fmt.Sprintf("wiki-import: %s → %s (%d pages, %d relations; %d links, %d see-also, %d catalogues",
		repo, scopeName, stats.Pages, stats.Relations, stats.Links, stats.SeeAlso, stats.Catalogues)
	if stats.DeadLinks > 0 {
		feedback += fmt.Sprintf("; %d dead links surfaced", stats.DeadLinks)
	}
	if stats.Pruned > 0 {
		feedback += fmt.Sprintf("; %d stale edges pruned", stats.Pruned)
	}
	if stats.RemovedEntities > 0 {
		feedback += fmt.Sprintf("; %d ghost entities removed", stats.RemovedEntities)
	}
	if stats.StaleEntities > 0 {
		feedback += fmt.Sprintf("; %d stale entities kept (facts reference them)", stats.StaleEntities)
	}
	feedback += ")"

	return NodeResult{
		Status:   StatusGreen,
		Outputs:  outputs,
		Feedback: feedback,
		Envelope: &v1alpha1.NodeResultEnvelope{
			Summary: fmt.Sprintf("wiki-import %s: %d pages, %d relations (%d mutations)", repo, stats.Pages, stats.Relations, len(rows)),
			Claims: []v1alpha1.Claim{{
				Type:       v1alpha1.ClaimKnowledgeScopeMutated,
				Binding:    scopeName,
				TrustClass: v1alpha1.ClaimTrustValidated,
				ExternalID: references[0].Identifier,
			}},
			References: references,
		},
	}, nil
}

// ---------------------------------------------------------------------------
// store-validate (KS item 10, ADR-0028 §3 — the wiki gate)
// ---------------------------------------------------------------------------

// StoreValidateConfig configures a "store-validate" node: the
// graph-grounded wiki gate. It parses the same checkout the import read
// and verifies the scope's graph against it: dead links, orphans,
// unlisted-by-catalog pages, ontology fit (type/directory, frontmatter),
// and store consistency (every page in the store under THIS repo's
// identity, with exactly the snapshot's structural edges).
//
// Node semantics follow the gate executor: violations are a RED node with
// the findings as feedback, not a system error.
type StoreValidateConfig struct {
	// Repo is the canonical wiki repo identity — resolves the scope with
	// the same folding the import used.
	Repo string `json:"repo"`
	// Dir is the checked-out wiki dir. Root overrides the page root (see
	// WikiImportConfig.Root).
	Dir  string `json:"dir"`
	Root string `json:"root,omitempty"`
}

// StoreValidateExecutor runs a "store-validate" node. Deterministic; no
// store mutation, so no evidence references (a read produces no evidence,
// like knowledge-read).
type StoreValidateExecutor struct {
	open KnowledgeStoreOpener
}

// NewStoreValidateExecutor creates the executor (nil-safe opener, same
// contract as the other knowledge nodes).
func NewStoreValidateExecutor(open KnowledgeStoreOpener) *StoreValidateExecutor {
	return &StoreValidateExecutor{open: open}
}

func (e *StoreValidateExecutor) Type() string           { return v1alpha1.NodeTypeStoreValidate }
func (e *StoreValidateExecutor) Deterministic() bool    { return true }
func (e *StoreValidateExecutor) ExecutionClass() string { return ExecutionClassWorkload }

// storeValidateFeedbackCap bounds the findings listed in the node's
// feedback (the envelope's payload carries the full list — actually the
// outputs carry counts; the feedback names the first N).
const storeValidateFeedbackCap = 25

func (e *StoreValidateExecutor) Execute(ctx context.Context, node v1alpha1.NodeSpec, env NodeEnv) (NodeResult, error) {
	ctx, span := observability.Tracer().Start(ctx, "graph.node.store-validate")
	defer span.End()
	span.SetAttributes(attribute.String("harmostes.node.id", node.ID))

	if e.open == nil {
		return errKnowledgeUnavailable(span)
	}

	cfg, err := parseConfigStrict[StoreValidateConfig](node.Config)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	repo := resolveTemplate(cfg.Repo, env.Inputs)
	dir := resolveTemplate(cfg.Dir, env.Inputs)
	root := resolveTemplate(cfg.Root, env.Inputs)
	if repo == "" || dir == "" {
		err := fmt.Errorf("store-validate config must resolve repo and dir (got repo=%q dir=%q)", repo, dir)
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(env.Workdir, dir)
	}
	if _, err := os.Stat(dir); err != nil {
		err := fmt.Errorf("store-validate: checkout dir %s does not exist — the clone node must run first", dir)
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	snap, err := wiki.Parse(dir, root)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "store-validate: " + err.Error()}, fmt.Errorf("store-validate: %w", err)
	}

	scopeName := wiki.ScopeFor(repo)
	st, err := e.open(ctx, scopeName)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "store-validate: " + err.Error()}, fmt.Errorf("store-validate: %w", err)
	}
	defer func() { _ = st.Close() }()

	rep, err := wiki.Validate(ctx, st, snap, repo)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "store-validate: " + err.Error()}, fmt.Errorf("store-validate: %w", err)
	}

	green := rep.Green()
	status := StatusFailed
	if green {
		status = StatusGreen
	}
	span.SetAttributes(
		attribute.String("harmostes.storevalidate.scope", scopeName),
		attribute.Bool("harmostes.storevalidate.green", green),
		attribute.Int("harmostes.storevalidate.violations", len(rep.Violations)),
	)

	var fb strings.Builder
	fmt.Fprintf(&fb, "store-validate: %s (%s): %d pages, %d violation(s)", repo, scopeName, rep.Pages, len(rep.Violations))
	if !green {
		fmt.Fprintf(&fb, " — %d dead link(s), %d orphan(s), %d uncatalogued, %d store drift, %d stale entities",
			rep.DeadLinks, rep.Orphans, rep.Uncatalogued, rep.StoreDrift, rep.StaleEntities)
		limit := len(rep.Violations)
		if limit > storeValidateFeedbackCap {
			limit = storeValidateFeedbackCap
		}
		for i := 0; i < limit; i++ {
			fmt.Fprintf(&fb, "\n  - %s", rep.Violations[i].String())
		}
		if len(rep.Violations) > limit {
			fmt.Fprintf(&fb, "\n  … and %d more", len(rep.Violations)-limit)
		}
	}

	return NodeResult{
		Status: status,
		Outputs: NodeOutputs{
			"scope":         scopeName,
			"green":         green,
			"violations":    fmt.Sprintf("%d", len(rep.Violations)),
			"deadLinks":     fmt.Sprintf("%d", rep.DeadLinks),
			"orphans":       fmt.Sprintf("%d", rep.Orphans),
			"uncatalogued":  fmt.Sprintf("%d", rep.Uncatalogued),
			"storeDrift":    fmt.Sprintf("%d", rep.StoreDrift),
			"staleEntities": fmt.Sprintf("%d", rep.StaleEntities),
		},
		Feedback: fb.String(),
	}, nil
}
