package graph

// Knowledge node executors (KS-2, ADR-0028): the graph kernel's two typed
// windows into the kernel-embedded Knowledge Store
// (internal/knowledge/store) — knowledge-write (one store mutation per
// node) and knowledge-read (the scope's read surface). Both execute inside
// the worker process: pure orchestration; kernel-side store access;
// optional workflow arming via annotation.
//
// Evidence contract (ADR-0005/0028): every write reports the store's OWN
// audit rows (MutationsFor) as EvidenceReferences, so a store mutation
// joins 1:1 to the Implementation Attempt's evidence chain on
// (attempt, node, inputSHA) — the envelope's Provenance travels the same
// triple. Arming rides the existing trigger-revision annotation rail: the
// node patches harmostes.dev/trigger-revision on each Workflow named in
// config.arm, and the controller's dueReason reports the wake honestly as
// "knowledge". No new Dapr topic — harmostes-events stays UI-only.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
	"github.com/Harmostes/harmostes/internal/observability"
)

// ---------------------------------------------------------------------------
// Op vocabulary
// ---------------------------------------------------------------------------

// Knowledge write ops (one mutation per node; the enum rides the config,
// following vela-app's action pattern).
const (
	KnowledgeOpUpsertEntity    = "upsert-entity"
	KnowledgeOpUpsertRelation  = "upsert-relation"
	KnowledgeOpAddFact         = "add-fact"
	KnowledgeOpRetractBySource = "retract-by-source"
)

// Knowledge read ops.
const (
	KnowledgeOpSearch = "search"
	KnowledgeOpEntity = "entity"
	KnowledgeOpStats  = "stats"
)

// knowledgeReadLimitDefault/Max: read outputs ride the lifecycle event and
// the checkpoint — an unbounded search would ship the whole scope into etcd
// status bytes. 20 is the store's own default; 50 is the hard cap.
const (
	knowledgeReadLimitDefault = 20
	knowledgeReadLimitMax     = 50
)

// knowledgeReadEntityMax bounds the entity dossier: RelationsFrom and
// FactsFor return UNBOUNDED per-entity lists (every relation from the
// entity, every fact in every status), and the dossier rides the lifecycle
// event and the checkpoint like every read output — etcd status bytes, not
// a feed. 100 is the per-list ceiling; when a list is cut the matching
// relationsTruncated/factsTruncated output says so explicitly — truncation
// is never silent.
const knowledgeReadEntityMax = 100

// ---------------------------------------------------------------------------
// Config types — every string field is template-resolved against
// env.Inputs ({{ .Nodes.<id>.<output> }} — the kernel-wide template
// grammar; the drift from the documented {{ nodes.<id>.outputs.<name> }}
// form is tracked in harmostes#1083), including Attributes values and Arm
// entries.
// ---------------------------------------------------------------------------

// KnowledgeWriteConfig configures a "knowledge-write" node: one store
// mutation against Scope. Exactly the chosen op's sub-config must be
// present — strict-parse + this check make a typo'd field fail loudly
// instead of silently no-op'ing a durable write.
type KnowledgeWriteConfig struct {
	// Scope is the Knowledge Scope name (its SQLite file under the
	// knowledge dir). The scope pattern is the store's entry validation.
	Scope string `json:"scope"`
	// Op is the mutation: upsert-entity | upsert-relation | add-fact |
	// retract-by-source.
	Op string `json:"op"`
	// InputSHA overrides the provenance input hash (the resolved source
	// content's hash). Empty → the canonical default: sha256 of the
	// resolved write request — content-addressed, so identical re-imports
	// carry the identical InputSHA (refresh semantics, not append).
	InputSHA string `json:"inputSHA,omitempty"`
	// Arm names Workflows to wake AFTER the mutation commits: each gets
	// harmostes.dev/trigger-revision = knowledge-<attempt>-<node>-<sha12>
	// (KnowledgeTriggerRevision) — the store change arms its consumers.
	Arm []string `json:"arm,omitempty"`

	Entity   *KnowledgeEntity   `json:"entity,omitempty"`
	Relation *KnowledgeRelation `json:"relation,omitempty"`
	Fact     *KnowledgeFact     `json:"fact,omitempty"`
	// SourceRef is the retract-by-source operand: retract every live fact
	// read from this source (the source no longer contains them).
	SourceRef string `json:"sourceRef,omitempty"`
}

// KnowledgeEntity upserts one entity. ID is importer-minted and stable
// across re-imports, so re-ingestion is upsert, not append.
type KnowledgeEntity struct {
	ID          string            `json:"id"`
	Kind        string            `json:"kind"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Attributes  map[string]string `json:"attributes,omitempty"`
}

// KnowledgeRelation upserts one directed edge; uniqueness is (from, to,
// kind) — re-import upserts.
type KnowledgeRelation struct {
	From        string            `json:"from"`
	To          string            `json:"to"`
	Kind        string            `json:"kind"`
	Description string            `json:"description,omitempty"`
	Attributes  map[string]string `json:"attributes,omitempty"`
}

// KnowledgeFact adds one fact; the store runs the conflict policy on it.
// Origin is the trust class (wiki | source | enriched) — required and
// validated before the store is opened. EffectiveAt is RFC3339, optional;
// it drives same-class recency in conflicts (zero when empty).
type KnowledgeFact struct {
	Subject     string `json:"subject"`
	Predicate   string `json:"predicate"`
	Object      string `json:"object"`
	Origin      string `json:"origin"`
	SourceRef   string `json:"sourceRef,omitempty"`
	EffectiveAt string `json:"effectiveAt,omitempty"`
}

// KnowledgeReadConfig configures a "knowledge-read" node.
type KnowledgeReadConfig struct {
	Scope string `json:"scope"`
	// Op is the read: search | entity | stats.
	Op string `json:"op"`
	// Query is the search operand (required for search; FTS query syntax
	// degrades to the store's LIKE sweep, never an error).
	Query string `json:"query,omitempty"`
	// Limit bounds search results; empty → 20, capped at 50 (outputs ride
	// the lifecycle event and the checkpoint — etcd status bytes, not a
	// feed).
	Limit string `json:"limit,omitempty"`
	// ID is the entity operand (required for entity).
	ID string `json:"id,omitempty"`
}

// ---------------------------------------------------------------------------
// KnowledgeWriteExecutor
// ---------------------------------------------------------------------------

// KnowledgeWriteExecutor runs a "knowledge-write" node. The store handle
// is per-call: opened at Execute start, closed on exit — no cache across
// nodes or runs (the file lives on the knowledge PVC, not in memory).
type KnowledgeWriteExecutor struct {
	open KnowledgeStoreOpener
	kube KubeClient // for arming; needed only when config.arm is set
}

// NewKnowledgeWriteExecutor creates the executor. Both deps are nil-safe:
// a nil opener fails execution with the operator instruction; a nil kube
// fails only when the config actually arms.
func NewKnowledgeWriteExecutor(open KnowledgeStoreOpener, kube KubeClient) *KnowledgeWriteExecutor {
	return &KnowledgeWriteExecutor{open: open, kube: kube}
}

func (e *KnowledgeWriteExecutor) Type() string           { return v1alpha1.NodeTypeKnowledgeWrite }
func (e *KnowledgeWriteExecutor) Deterministic() bool    { return true }
func (e *KnowledgeWriteExecutor) ExecutionClass() string { return ExecutionClassPureOrchestration }

func (e *KnowledgeWriteExecutor) Execute(ctx context.Context, node v1alpha1.NodeSpec, env NodeEnv) (NodeResult, error) {
	ctx, span := observability.Tracer().Start(ctx, "graph.node.knowledge-write")
	defer span.End()
	span.SetAttributes(attribute.String("harmostes.node.id", node.ID))

	if e.open == nil {
		return errKnowledgeUnavailable(span)
	}

	cfg, err := parseConfigStrict[KnowledgeWriteConfig](node.Config)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	if env.Attempt == "" {
		err := errors.New("knowledge-write requires an Implementation Attempt (HARMOSTES_ATTEMPT unset): store lineage is attempt-scoped (ADR-0028 §6)")
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	// Resolve every declared string against upstream outputs FIRST, then
	// validate the resolved shape once, before the store is even opened:
	// templates cannot hide a missing field from validation, and an
	// invalid request must not touch the scope.
	req := resolveKnowledgeWrite(cfg, env.Inputs)
	if err := validateKnowledgeWrite(cfg, &req); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	// Scope/op name the work before it starts — same ordering as the dapr
	// and deploy executors.
	span.SetAttributes(
		attribute.String("harmostes.knowledge.scope", req.Scope),
		attribute.String("harmostes.knowledge.op", req.Op),
	)

	prov := model.Provenance{
		Attempt:  env.Attempt,
		Node:     node.ID,
		InputSHA: req.inputSHA,
		At:       time.Now().UTC(),
	}

	st, err := e.open(ctx, req.Scope)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "knowledge-write: " + err.Error()}, fmt.Errorf("knowledge-write: %w", err)
	}
	defer func() { _ = st.Close() }()

	ref, addRes, retracted, err := applyKnowledgeWrite(ctx, st, req, prov)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "knowledge-write: " + err.Error()}, fmt.Errorf("knowledge-write: %w", err)
	}

	// The store's OWN audit rows are the evidence — never the executor's
	// intent. This is the join: the same (attempt, node, inputSHA) triple
	// the references carry is what MutationsFor selects on.
	rows, err := st.MutationsFor(ctx, prov)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "knowledge-write: " + err.Error()}, fmt.Errorf("knowledge-write: %w", err)
	}
	if len(rows) == 0 {
		err := fmt.Errorf("knowledge-write: %s wrote no audit row", req.Op)
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	span.SetAttributes(attribute.Int("harmostes.knowledge.mutations", len(rows)))

	references := make([]v1alpha1.EvidenceReference, 0, len(rows))
	identifiers := make([]string, 0, len(rows))
	for _, r := range rows {
		id := r.Kind + ":" + r.Ref
		identifiers = append(identifiers, id)
		references = append(references, v1alpha1.EvidenceReference{
			Binding:    req.Scope,
			Kind:       v1alpha1.EvidenceKindKnowledgeMutation,
			Identifier: id,
		})
	}

	outputs := NodeOutputs{
		"scope": req.Scope,
		"op":    req.Op,
		"ref":   ref,
	}
	payload := map[string]any{
		"scope":     req.Scope,
		"op":        req.Op,
		"ref":       ref,
		"inputSHA":  prov.InputSHA,
		"attempt":   prov.Attempt,
		"node":      prov.Node,
		"mutations": identifiers,
	}
	if addRes != nil {
		// add-fact's adjudication detail: the conflict policy's outcome is
		// part of what the mutation DID, so it rides the outputs (lifecycle
		// event + checkpoint) and the payload alike.
		outputs["factId"] = addRes.FactID
		outputs["action"] = addRes.Action
		outputs["rule"] = addRes.Resolution.Rule
		outputs["status"] = string(addRes.Resolution.IncomingStatus)
		outputs["superseded"] = addRes.Resolution.SupersededIDs
		outputs["conflicting"] = addRes.Resolution.ConflictingIDs
		payload["factId"] = addRes.FactID
		payload["action"] = addRes.Action
		payload["rule"] = addRes.Resolution.Rule
		payload["status"] = string(addRes.Resolution.IncomingStatus)
		payload["superseded"] = addRes.Resolution.SupersededIDs
		payload["conflicting"] = addRes.Resolution.ConflictingIDs
	}
	if req.Op == KnowledgeOpRetractBySource {
		outputs["retracted"] = retracted
		payload["retracted"] = retracted
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		// map[string]any over plain values: a failure is a programmer error.
		return NodeResult{Status: StatusFailed, Feedback: "knowledge-write: payload: " + err.Error()}, fmt.Errorf("knowledge-write: payload: %w", err)
	}

	result := NodeResult{
		Status:  StatusGreen,
		Outputs: outputs,
		Envelope: &v1alpha1.NodeResultEnvelope{
			Summary: fmt.Sprintf("knowledge-write %s %s: %d mutation(s)", req.Op, req.Scope, len(rows)),
			Payload: rawPayload,
			Claims: []v1alpha1.Claim{{
				Type:    v1alpha1.ClaimKnowledgeScopeMutated,
				Binding: req.Scope,
				// The write executor is deterministic, so this validated
				// class survives claim.Enforce — a committed store row IS
				// the deterministic validation of the claim.
				TrustClass: v1alpha1.ClaimTrustValidated,
				ExternalID: references[0].Identifier,
			}},
			References: references,
		},
	}

	// Arming rides the existing trigger-revision rail: the store change
	// wakes the Workflows that consume it. Runs only when the config arms;
	// a nil kube is an arming-time failure, never a config-time one.
	if len(req.Arm) > 0 {
		if e.kube == nil {
			err := fmt.Errorf("knowledge-write: arming requires a Kubernetes client — mutation committed (scope=%s, ref=%s) but nothing was armed", req.Scope, ref)
			span.SetStatus(codes.Error, err.Error())
			result.Status = StatusFailed
			result.Feedback = err.Error()
			// The retained envelope must not sound green: Feedback does not
			// survive into status.nodeResults, the Summary does.
			result.Envelope.Summary = "knowledge-write: mutation committed but arming failed: no Kubernetes client"
			return result, err
		}
		rev := v1alpha1.KnowledgeTriggerRevision(prov.Attempt, node.ID, prov.InputSHA)
		for _, name := range req.Arm {
			if aerr := e.kube.AnnotateResource(ctx, "harmostes.dev/v1alpha1", "Workflow", name, env.Namespace, map[string]string{
				v1alpha1.TriggerRevisionAnnotation: rev,
			}); aerr != nil {
				err := fmt.Errorf("knowledge-write: mutation committed (scope=%s, ref=%s) but arming workflow %s failed: %w", req.Scope, ref, name, aerr)
				span.SetStatus(codes.Error, err.Error())
				result.Status = StatusFailed
				result.Feedback = err.Error()
				result.Envelope.Summary = fmt.Sprintf("knowledge-write: mutation committed but arming failed: workflow %s: %v", name, aerr)
				return result, err
			}
		}
	}

	return result, nil
}

// resolvedWrite is the template-resolved write request: the one shape the
// rest of Execute consumes (resolve first, validate once — everything
// downstream trusts this struct).
type resolvedWrite struct {
	Scope    string
	Op       string
	Arm      []string
	inputSHA string

	entity      *KnowledgeEntity
	relation    *KnowledgeRelation
	fact        *KnowledgeFact
	effectiveAt time.Time
	sourceRef   string
}

// resolveKnowledgeWrite resolves every config string against upstream node
// outputs, picks the op's request, and computes the provenance input hash:
// the config override when set, else sha256 over the canonical JSON of
// {"op":<op>,"request":<resolved payload>}. Content-addressed and
// attempt-independent, so identical re-imports yield the identical
// InputSHA — the store treats the repeat as a refresh, not a new fact.
func resolveKnowledgeWrite(cfg KnowledgeWriteConfig, inputs map[string]NodeOutputs) resolvedWrite {
	r := resolvedWrite{
		Scope: resolveTemplate(cfg.Scope, inputs),
		Op:    resolveTemplate(cfg.Op, inputs),
		Arm:   make([]string, 0, len(cfg.Arm)),
	}
	for _, name := range cfg.Arm {
		r.Arm = append(r.Arm, resolveTemplate(name, inputs))
	}
	var request any
	switch r.Op {
	case KnowledgeOpUpsertEntity:
		if cfg.Entity != nil {
			e := *cfg.Entity
			e.ID = resolveTemplate(e.ID, inputs)
			e.Kind = resolveTemplate(e.Kind, inputs)
			e.Name = resolveTemplate(e.Name, inputs)
			e.Description = resolveTemplate(e.Description, inputs)
			e.Attributes = resolveStringMap(e.Attributes, inputs)
			r.entity = &e
			request = e
		}
	case KnowledgeOpUpsertRelation:
		if cfg.Relation != nil {
			rel := *cfg.Relation
			rel.From = resolveTemplate(rel.From, inputs)
			rel.To = resolveTemplate(rel.To, inputs)
			rel.Kind = resolveTemplate(rel.Kind, inputs)
			rel.Description = resolveTemplate(rel.Description, inputs)
			rel.Attributes = resolveStringMap(rel.Attributes, inputs)
			r.relation = &rel
			request = rel
		}
	case KnowledgeOpAddFact:
		if cfg.Fact != nil {
			f := *cfg.Fact
			f.Subject = resolveTemplate(f.Subject, inputs)
			f.Predicate = resolveTemplate(f.Predicate, inputs)
			f.Object = resolveTemplate(f.Object, inputs)
			f.Origin = resolveTemplate(f.Origin, inputs)
			f.SourceRef = resolveTemplate(f.SourceRef, inputs)
			f.EffectiveAt = resolveTemplate(f.EffectiveAt, inputs)
			r.fact = &f
			request = f
		}
	case KnowledgeOpRetractBySource:
		r.sourceRef = resolveTemplate(cfg.SourceRef, inputs)
		request = r.sourceRef
	}
	if cfg.InputSHA != "" {
		r.inputSHA = resolveTemplate(cfg.InputSHA, inputs)
		return r
	}
	// Canonical default: json.Marshal (map keys sorted, struct field order
	// fixed) — deterministic across runs, independent of attempt and time.
	seed := struct {
		Op      string `json:"op"`
		Request any    `json:"request"`
	}{Op: r.Op, Request: request}
	b, err := json.Marshal(seed)
	if err != nil {
		// Plain structs/maps of strings: a failure is a programmer error.
		panic(fmt.Sprintf("knowledge-write: canonical input hash: %v", err))
	}
	sum := sha256.Sum256(b)
	r.inputSHA = hex.EncodeToString(sum[:])
	return r
}

// resolveStringMap resolves every value of an attributes map against
// upstream outputs (keys are literal identifiers, values may template).
func resolveStringMap(m map[string]string, inputs map[string]NodeOutputs) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = resolveTemplate(v, inputs)
	}
	return out
}

// validateKnowledgeWrite checks the resolved request exactly once, before
// the store is opened: scope, known op, EXACTLY the op's sub-config, and
// the op's required fields. Every error carries the "knowledge-write:"
// prefix — the node type is the failure's address.
func validateKnowledgeWrite(cfg KnowledgeWriteConfig, r *resolvedWrite) error {
	// Unresolved-template sweep, one pass with the resolved-empty guards,
	// before the store opens: the store is durable, so a resolved value
	// still carrying template output must never reach it — "<no value>"
	// is what text/template renders when the referenced node or output is
	// missing (e.g. after an upstream rename), and a raw "{{" remnant
	// means the template failed to parse or execute and the ORIGINAL
	// string passed through. Either committed on a green node is silent
	// knowledge loss. The resolved-empty guards ride the same pass: an
	// inputSHA that vanished into the canonical-SHA default would break
	// the evidence join's content address; an arm entry that resolved
	// away would wake nothing while the mutation reports green.
	check := func(what, value string) error {
		return checkResolved("knowledge-write", what, value)
	}
	if err := check("scope", r.Scope); err != nil {
		return err
	}
	if err := check("op", r.Op); err != nil {
		return err
	}
	for _, name := range r.Arm {
		if err := check("arm entry", name); err != nil {
			return err
		}
		if name == "" {
			return errors.New("knowledge-write: arm entry resolved to an empty value")
		}
	}
	if cfg.InputSHA != "" {
		if err := check("inputSHA", r.inputSHA); err != nil {
			return err
		}
		if r.inputSHA == "" {
			return errors.New("knowledge-write: inputSHA resolved to an empty value")
		}
	}
	switch {
	case r.Scope == "":
		return errors.New("knowledge-write: scope is required")
	case r.Op == "":
		return errors.New("knowledge-write: op is required")
	}
	switch r.Op {
	case KnowledgeOpUpsertEntity:
		if cfg.Entity == nil {
			return errors.New("knowledge-write: op upsert-entity requires the entity config")
		}
		if stray := straySubConfig(cfg, KnowledgeOpUpsertEntity); stray != "" {
			return fmt.Errorf("knowledge-write: op upsert-entity allows only the entity config (stray %s set)", stray)
		}
		if err := checkResolvedEntity("knowledge-write", r.entity); err != nil {
			return err
		}
		switch {
		case r.entity.ID == "":
			return errors.New("knowledge-write: entity id is required")
		case r.entity.Kind == "":
			return fmt.Errorf("knowledge-write: entity %s: kind is required", r.entity.ID)
		case r.entity.Name == "":
			return fmt.Errorf("knowledge-write: entity %s: name is required", r.entity.ID)
		}
	case KnowledgeOpUpsertRelation:
		if cfg.Relation == nil {
			return errors.New("knowledge-write: op upsert-relation requires the relation config")
		}
		if stray := straySubConfig(cfg, KnowledgeOpUpsertRelation); stray != "" {
			return fmt.Errorf("knowledge-write: op upsert-relation allows only the relation config (stray %s set)", stray)
		}
		if err := checkResolvedRelation("knowledge-write", r.relation); err != nil {
			return err
		}
		switch {
		case r.relation.From == "" || r.relation.To == "":
			return errors.New("knowledge-write: relation from and to are required")
		case r.relation.Kind == "":
			return fmt.Errorf("knowledge-write: relation %s->%s: kind is required", r.relation.From, r.relation.To)
		}
	case KnowledgeOpAddFact:
		if cfg.Fact == nil {
			return errors.New("knowledge-write: op add-fact requires the fact config")
		}
		if stray := straySubConfig(cfg, KnowledgeOpAddFact); stray != "" {
			return fmt.Errorf("knowledge-write: op add-fact allows only the fact config (stray %s set)", stray)
		}
		if err := checkResolvedFact("knowledge-write", r.fact); err != nil {
			return err
		}
		switch {
		case r.fact.Subject == "" || r.fact.Predicate == "" || r.fact.Object == "":
			return errors.New("knowledge-write: fact subject, predicate and object are required")
		case !model.Origin(r.fact.Origin).Valid():
			return fmt.Errorf("knowledge-write: fact origin %q invalid (want wiki | source | enriched)", r.fact.Origin)
		}
		if r.fact.EffectiveAt != "" {
			at, err := time.Parse(time.RFC3339, r.fact.EffectiveAt)
			if err != nil {
				return fmt.Errorf("knowledge-write: fact effectiveAt %q: RFC3339 required: %w", r.fact.EffectiveAt, err)
			}
			r.effectiveAt = at
		}
	case KnowledgeOpRetractBySource:
		if stray := straySubConfig(cfg, KnowledgeOpRetractBySource); stray != "" {
			return fmt.Errorf("knowledge-write: op retract-by-source allows only sourceRef (stray %s set)", stray)
		}
		if err := check("sourceRef", r.sourceRef); err != nil {
			return err
		}
		if r.sourceRef == "" {
			return errors.New("knowledge-write: retract requires sourceRef")
		}
	default:
		return fmt.Errorf("knowledge-write: unknown op %q (want upsert-entity | upsert-relation | add-fact | retract-by-source)", r.Op)
	}
	return nil
}

// checkResolved refuses a resolved config string that still carries
// unresolved template output. "<no value>" is what text/template renders
// when the referenced node or output does not exist (e.g. after an
// upstream rename); a raw "{{" remnant means the template failed to parse
// or execute outright and the original string passed through. The
// Knowledge Store is durable — committing either is silent knowledge loss
// on a green node, so both are refused before the store is opened.
func checkResolved(prefix, what, value string) error {
	if strings.Contains(value, "<no value>") || strings.Contains(value, "{{") {
		return fmt.Errorf("%s: %s did not resolve to a concrete value (refusing to write unresolved template output to the durable store): %s", prefix, what, value)
	}
	return nil
}

// checkResolvedAttributes sweeps an attributes map — keys and values (the
// resolver resolves values only, so a templated key never resolves at all).
func checkResolvedAttributes(prefix, owner string, attrs map[string]string) error {
	for k, v := range attrs {
		if err := checkResolved(prefix, owner+" attribute key", k); err != nil {
			return err
		}
		if err := checkResolved(prefix, owner+" attribute "+k, v); err != nil {
			return err
		}
	}
	return nil
}

// checkResolvedEntity sweeps an entity sub-config for unresolved template
// output (see checkResolved).
func checkResolvedEntity(prefix string, e *KnowledgeEntity) error {
	for _, f := range []struct{ what, value string }{
		{"entity id", e.ID},
		{"entity kind", e.Kind},
		{"entity name", e.Name},
		{"entity description", e.Description},
	} {
		if err := checkResolved(prefix, f.what, f.value); err != nil {
			return err
		}
	}
	return checkResolvedAttributes(prefix, "entity", e.Attributes)
}

// checkResolvedRelation sweeps a relation sub-config for unresolved
// template output (see checkResolved).
func checkResolvedRelation(prefix string, rel *KnowledgeRelation) error {
	for _, f := range []struct{ what, value string }{
		{"relation from", rel.From},
		{"relation to", rel.To},
		{"relation kind", rel.Kind},
		{"relation description", rel.Description},
	} {
		if err := checkResolved(prefix, f.what, f.value); err != nil {
			return err
		}
	}
	return checkResolvedAttributes(prefix, "relation", rel.Attributes)
}

// checkResolvedFact sweeps a fact sub-config for unresolved template
// output (see checkResolved).
func checkResolvedFact(prefix string, f *KnowledgeFact) error {
	for _, field := range []struct{ what, value string }{
		{"fact subject", f.Subject},
		{"fact predicate", f.Predicate},
		{"fact object", f.Object},
		{"fact origin", f.Origin},
		{"fact sourceRef", f.SourceRef},
		{"fact effectiveAt", f.EffectiveAt},
	} {
		if err := checkResolved(prefix, field.what, field.value); err != nil {
			return err
		}
	}
	return nil
}

// straySubConfig reports the name of a sub-config set that does not belong
// to the op — the one-sub-config invariant. A stray pointer means one of
// the two configs was a typo, and a typo'd durable write is silent
// knowledge loss: refuse before the store is touched. sourceRef counts as
// a stray everywhere except retract-by-source (the fact's own sourceRef
// lives inside KnowledgeFact).
func straySubConfig(cfg KnowledgeWriteConfig, op string) string {
	set := map[string]bool{
		"entity":    cfg.Entity != nil,
		"relation":  cfg.Relation != nil,
		"fact":      cfg.Fact != nil,
		"sourceRef": cfg.SourceRef != "",
	}
	own := map[string]string{
		KnowledgeOpUpsertEntity:    "entity",
		KnowledgeOpUpsertRelation:  "relation",
		KnowledgeOpAddFact:         "fact",
		KnowledgeOpRetractBySource: "sourceRef",
	}
	for _, name := range []string{"entity", "relation", "fact", "sourceRef"} {
		if set[name] && name != own[op] {
			return name
		}
	}
	return ""
}

// applyKnowledgeWrite performs the one mutation the op names and returns
// its canonical ref (the Outputs.ref value), the add-fact adjudication
// (nil for every other op), and the retract count (0 except retract).
func applyKnowledgeWrite(ctx context.Context, st *store.ScopeStore, r resolvedWrite, provenance model.Provenance) (string, *store.AddFactResult, int64, error) {
	switch r.Op {
	case KnowledgeOpUpsertEntity:
		if err := st.UpsertEntity(ctx, model.EntityWrite{
			ID: r.entity.ID, Kind: r.entity.Kind, Name: r.entity.Name,
			Description: r.entity.Description, Attributes: r.entity.Attributes,
			Provenance: provenance,
		}); err != nil {
			return "", nil, 0, err
		}
		return r.entity.ID, nil, 0, nil
	case KnowledgeOpUpsertRelation:
		if err := st.UpsertRelation(ctx, model.RelationWrite{
			FromID: r.relation.From, ToID: r.relation.To, Kind: r.relation.Kind,
			Description: r.relation.Description, Attributes: r.relation.Attributes,
			Provenance: provenance,
		}); err != nil {
			return "", nil, 0, err
		}
		return r.relation.From + "->" + r.relation.To + ":" + r.relation.Kind, nil, 0, nil
	case KnowledgeOpAddFact:
		res, err := st.AddFact(ctx, model.FactWrite{
			SubjectID: r.fact.Subject, Predicate: r.fact.Predicate, Object: r.fact.Object,
			Origin: model.Origin(r.fact.Origin), SourceRef: r.fact.SourceRef,
			EffectiveAt: r.effectiveAt, Provenance: provenance,
		})
		if err != nil {
			return "", nil, 0, err
		}
		return strconv.FormatInt(res.FactID, 10), &res, 0, nil
	case KnowledgeOpRetractBySource:
		n, err := st.RetractBySource(ctx, r.sourceRef, provenance)
		if err != nil {
			return "", nil, 0, err
		}
		return r.sourceRef, nil, n, nil
	}
	return "", nil, 0, fmt.Errorf("knowledge-write: unreachable op %q (validated)", r.Op)
}

// ---------------------------------------------------------------------------
// KnowledgeReadExecutor
// ---------------------------------------------------------------------------

// KnowledgeReadExecutor runs a "knowledge-read" node: search | entity |
// stats against one scope. Reads produce no evidence — no Claims, no
// References. A read requires no Attempt: knowledge nodes authorize
// trivially, and reading is not lineage.
type KnowledgeReadExecutor struct {
	open KnowledgeStoreOpener
}

// NewKnowledgeReadExecutor creates the executor; nil-safe on the opener.
func NewKnowledgeReadExecutor(open KnowledgeStoreOpener) *KnowledgeReadExecutor {
	return &KnowledgeReadExecutor{open: open}
}

func (e *KnowledgeReadExecutor) Type() string           { return v1alpha1.NodeTypeKnowledgeRead }
func (e *KnowledgeReadExecutor) Deterministic() bool    { return true }
func (e *KnowledgeReadExecutor) ExecutionClass() string { return ExecutionClassPureOrchestration }

func (e *KnowledgeReadExecutor) Execute(ctx context.Context, node v1alpha1.NodeSpec, env NodeEnv) (NodeResult, error) {
	ctx, span := observability.Tracer().Start(ctx, "graph.node.knowledge-read")
	defer span.End()
	span.SetAttributes(attribute.String("harmostes.node.id", node.ID))

	if e.open == nil {
		return errKnowledgeUnavailable(span)
	}

	cfg, err := parseConfigStrict[KnowledgeReadConfig](node.Config)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	scope := resolveTemplate(cfg.Scope, env.Inputs)
	op := resolveTemplate(cfg.Op, env.Inputs)

	// Validate once, before the store opens.
	switch {
	case scope == "":
		err = errors.New("knowledge-read: scope is required")
	case op == "":
		err = errors.New("knowledge-read: op is required")
	}
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}
	limit := knowledgeReadLimitDefault
	if cfg.Limit != "" {
		resolvedLimit := resolveTemplate(cfg.Limit, env.Inputs)
		n, perr := strconv.Atoi(resolvedLimit)
		if perr != nil {
			err := fmt.Errorf("knowledge-read: limit %q: integer required", resolvedLimit)
			span.SetStatus(codes.Error, err.Error())
			return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
		}
		switch {
		case n <= 0:
			limit = knowledgeReadLimitDefault
		case n > knowledgeReadLimitMax:
			limit = knowledgeReadLimitMax
		default:
			limit = n
		}
	}
	query := resolveTemplate(cfg.Query, env.Inputs)
	id := resolveTemplate(cfg.ID, env.Inputs)
	// Unresolved-template sweep (see checkResolved): a scope or operand
	// still carrying template output must not reach the store — the search
	// would run against the literal remnant (green, wrong results) and the
	// entity dossier would report a green found=false for a typo'd path.
	for _, field := range []struct{ what, value string }{
		{"scope", scope},
		{"query", query},
		{"id", id},
	} {
		if err := checkResolved("knowledge-read", field.what, field.value); err != nil {
			span.SetStatus(codes.Error, err.Error())
			return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
		}
	}
	switch op {
	case KnowledgeOpSearch:
		if query == "" {
			err = errors.New("knowledge-read: op search requires query")
		}
	case KnowledgeOpEntity:
		if id == "" {
			err = errors.New("knowledge-read: op entity requires id")
		}
	case KnowledgeOpStats:
	default:
		err = fmt.Errorf("knowledge-read: unknown op %q (want search | entity | stats)", op)
	}
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: err.Error()}, err
	}

	// Scope/op name the work before it starts — same ordering as the dapr
	// and deploy executors.
	span.SetAttributes(
		attribute.String("harmostes.knowledge.scope", scope),
		attribute.String("harmostes.knowledge.op", op),
	)

	st, err := e.open(ctx, scope)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return NodeResult{Status: StatusFailed, Feedback: "knowledge-read: " + err.Error()}, fmt.Errorf("knowledge-read: %w", err)
	}
	defer func() { _ = st.Close() }()

	var outputs NodeOutputs
	count := 0
	switch op {
	case KnowledgeOpSearch:
		entities, serr := st.SearchEntities(ctx, query, limit)
		if serr != nil {
			span.SetStatus(codes.Error, serr.Error())
			return NodeResult{Status: StatusFailed, Feedback: "knowledge-read: " + serr.Error()}, fmt.Errorf("knowledge-read: %w", serr)
		}
		results := make([]map[string]any, 0, len(entities))
		for _, en := range entities {
			results = append(results, map[string]any{
				"id":          en.ID,
				"kind":        en.Kind,
				"name":        en.Name,
				"description": en.Description,
			})
		}
		count = len(results)
		outputs = NodeOutputs{"results": results, "count": count}
	case KnowledgeOpEntity:
		en, serr := st.Entity(ctx, id)
		if errors.Is(serr, store.ErrNotFound) {
			// The dapr-state-get contract: a miss is a GREEN result with
			// found=false, not an error — absence is a fact, not a fault.
			outputs = NodeOutputs{"found": false}
			count = 0
			break
		}
		if serr != nil {
			span.SetStatus(codes.Error, serr.Error())
			return NodeResult{Status: StatusFailed, Feedback: "knowledge-read: " + serr.Error()}, fmt.Errorf("knowledge-read: %w", serr)
		}
		relations, serr := st.RelationsFrom(ctx, id)
		if serr != nil {
			span.SetStatus(codes.Error, serr.Error())
			return NodeResult{Status: StatusFailed, Feedback: "knowledge-read: " + serr.Error()}, fmt.Errorf("knowledge-read: %w", serr)
		}
		relationsTruncated := len(relations) > knowledgeReadEntityMax
		if relationsTruncated {
			relations = relations[:knowledgeReadEntityMax]
		}
		facts, serr := st.FactsFor(ctx, id)
		if serr != nil {
			span.SetStatus(codes.Error, serr.Error())
			return NodeResult{Status: StatusFailed, Feedback: "knowledge-read: " + serr.Error()}, fmt.Errorf("knowledge-read: %w", serr)
		}
		factsTruncated := len(facts) > knowledgeReadEntityMax
		if factsTruncated {
			facts = facts[:knowledgeReadEntityMax]
		}
		count = 1
		// Facts stay ALL statuses (current, superseded, conflicting,
		// retracted — ADR-0028: ambiguity must surface, not be filtered).
		outputs = NodeOutputs{
			"found":              true,
			"entity":             entityToMap(en),
			"relations":          relationsToMaps(relations),
			"facts":              factsToMaps(facts),
			"relationsTruncated": relationsTruncated,
			"factsTruncated":     factsTruncated,
		}
	case KnowledgeOpStats:
		stats, serr := st.Stats(ctx)
		if serr != nil {
			span.SetStatus(codes.Error, serr.Error())
			return NodeResult{Status: StatusFailed, Feedback: "knowledge-read: " + serr.Error()}, fmt.Errorf("knowledge-read: %w", serr)
		}
		count = int(stats.Mutations)
		outputs = NodeOutputs{
			"entities":         stats.Entities,
			"relations":        stats.Relations,
			"factsCurrent":     stats.FactsCurrent,
			"factsSuperseded":  stats.FactsSuperseded,
			"factsConflicting": stats.FactsConflicting,
			"factsRetracted":   stats.FactsRetracted,
			"decisionRecords":  stats.DecisionRecords,
			"mutations":        stats.Mutations,
		}
	}

	span.SetAttributes(attribute.Int("harmostes.knowledge.count", count))

	payload, err := json.Marshal(map[string]any{
		"scope": scope,
		"op":    op,
		"count": count,
	})
	if err != nil {
		return NodeResult{Status: StatusFailed, Feedback: "knowledge-read: payload: " + err.Error()}, fmt.Errorf("knowledge-read: payload: %w", err)
	}

	return NodeResult{
		Status:  StatusGreen,
		Outputs: outputs,
		Envelope: &v1alpha1.NodeResultEnvelope{
			Summary: fmt.Sprintf("knowledge-read %s %s: %d result(s)", op, scope, count),
			Payload: payload,
			// NO Claims, NO References: a read is not evidence.
		},
	}, nil
}

func entityToMap(en model.Entity) map[string]any {
	return map[string]any{
		"id":          en.ID,
		"kind":        en.Kind,
		"name":        en.Name,
		"description": en.Description,
		"attributes":  en.Attributes,
	}
}

func relationsToMaps(rels []model.Relation) []map[string]any {
	out := make([]map[string]any, 0, len(rels))
	for _, r := range rels {
		out = append(out, map[string]any{
			"from":        r.FromID,
			"to":          r.ToID,
			"kind":        r.Kind,
			"description": r.Description,
		})
	}
	return out
}

func factsToMaps(facts []model.Fact) []map[string]any {
	out := make([]map[string]any, 0, len(facts))
	for _, f := range facts {
		out = append(out, map[string]any{
			"id":           f.ID,
			"subject":      f.SubjectID,
			"predicate":    f.Predicate,
			"object":       f.Object,
			"origin":       string(f.Origin),
			"status":       string(f.Status),
			"sourceRef":    f.SourceRef,
			"supersededBy": f.SupersededBy,
		})
	}
	return out
}
