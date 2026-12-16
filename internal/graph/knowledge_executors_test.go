package graph

// KS-2 executor matrix (ADR-0028): every knowledge-write/knowledge-read
// contract branch against the REAL store (KnowledgeDirOpener over
// t.TempDir()) — the store is kernel-owned, so no mocking (house rule).
// The evidence join, the input hash, the arming rail, and the read shapes
// are pinned here; the full workflow composition lives in
// knowledge_workflow_test.go.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// countingOpener wraps KnowledgeDirOpener and counts opens — the
// "validate before the store is touched" tests read the counter.
type countingOpener struct {
	calls int
}

func newCountingOpener(t *testing.T) (*countingOpener, KnowledgeStoreOpener) {
	t.Helper()
	inner := KnowledgeDirOpener(t.TempDir())
	c := &countingOpener{}
	return c, KnowledgeStoreOpener(func(ctx context.Context, scope string) (*store.ScopeStore, error) {
		c.calls++
		return inner(ctx, scope)
	})
}

func knowledgeWriteNode(id string, cfg KnowledgeWriteConfig) v1alpha1.NodeSpec {
	return v1alpha1.NodeSpec{ID: id, Type: "knowledge-write", Config: mustJSONRaw(cfg)}
}

func knowledgeReadNode(id string, cfg KnowledgeReadConfig) v1alpha1.NodeSpec {
	return v1alpha1.NodeSpec{ID: id, Type: "knowledge-read", Config: mustJSONRaw(cfg)}
}

// mustJSONRaw marshals without a testing.T — a plain marshal of config
// structs cannot fail.
func mustJSONRaw(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func writeEnv(attempt string) NodeEnv {
	return NodeEnv{Attempt: attempt, Namespace: "harmostes", Inputs: map[string]NodeOutputs{}}
}

func entityWriteCfg(id string) KnowledgeWriteConfig {
	return KnowledgeWriteConfig{
		Scope: "wiki-harmostes",
		Op:    KnowledgeOpUpsertEntity,
		Entity: &KnowledgeEntity{
			ID:          id,
			Kind:        "page",
			Name:        "Home",
			Description: "The wiki root.",
			Attributes:  map[string]string{"source": "wiki"},
		},
	}
}

func factWriteCfg(subject, object string) KnowledgeWriteConfig {
	return KnowledgeWriteConfig{
		Scope: "wiki-harmostes",
		Op:    KnowledgeOpAddFact,
		Fact: &KnowledgeFact{
			Subject:   subject,
			Predicate: "status",
			Object:    object,
			Origin:    "wiki",
			SourceRef: "wiki/Home.md",
		},
	}
}

// payloadMap decodes a write envelope's payload — the operator/observer's
// read of what the node did.
func payloadMap(t *testing.T, r NodeResult) map[string]any {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(r.Envelope.Payload, &p); err != nil {
		t.Fatalf("payload is not a JSON object: %v (%s)", err, string(r.Envelope.Payload))
	}
	return p
}

// --- unavailability + config validation: fail BEFORE the store is touched ---

func TestKnowledgeWriteNilOpener(t *testing.T) {
	exec := NewKnowledgeWriteExecutor(nil, nil)
	node := knowledgeWriteNode("w", entityWriteCfg("wiki/Home"))
	_, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err == nil || !strings.Contains(err.Error(), "HARMOSTES_KNOWLEDGE_DIR") {
		t.Fatalf("nil opener must fail with the operator instruction, got %v", err)
	}
}

func TestKnowledgeWriteMalformedConfigFails(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	// "entityi" is a typo'd field: a durable write silently no-op'ing is
	// silent knowledge loss, so the strict parse must refuse.
	node := v1alpha1.NodeSpec{
		ID: "w", Type: "knowledge-write",
		Config: []byte(`{"scope":"s","op":"upsert-entity","entityi":{"id":"x"}}`),
	}
	_, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err == nil || !strings.Contains(err.Error(), "parse config") {
		t.Fatalf("unknown config field must fail the strict parse, got %v", err)
	}
	if count.calls != 0 {
		t.Fatalf("malformed config must not open the store, opens=%d", count.calls)
	}
}

func TestKnowledgeWriteUnknownOpFails(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	node := knowledgeWriteNode("w", KnowledgeWriteConfig{Scope: "wiki-harmostes", Op: "upsert-everything"})
	_, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err == nil || !strings.Contains(err.Error(), `unknown op "upsert-everything"`) {
		t.Fatalf("unknown op must fail, got %v", err)
	}
	if count.calls != 0 {
		t.Fatalf("unknown op must not open the store, opens=%d", count.calls)
	}
}

func TestKnowledgeWriteWrongSubConfigFails(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	cfg := factWriteCfg("wiki/Home", "v1")
	cfg.Entity = &KnowledgeEntity{ID: "stray", Kind: "page", Name: "Stray"} // stray beside op add-fact
	node := knowledgeWriteNode("w", cfg)
	_, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err == nil || !strings.Contains(err.Error(), "stray entity") {
		t.Fatalf("op add-fact with entity set must fail, got %v", err)
	}
	if count.calls != 0 {
		t.Fatalf("stray sub-config must not open the store, opens=%d", count.calls)
	}
}

func TestKnowledgeWriteInvalidOriginFailsBeforeOpen(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	cfg := factWriteCfg("wiki/Home", "v1")
	cfg.Fact.Origin = "vibes"
	node := knowledgeWriteNode("w", cfg)
	_, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err == nil || !strings.Contains(err.Error(), `origin "vibes" invalid`) {
		t.Fatalf("invalid origin must fail, got %v", err)
	}
	if count.calls != 0 {
		t.Fatalf("invalid origin must not open the store (validate before touch), opens=%d", count.calls)
	}
}

func TestKnowledgeWriteInvalidEffectiveAtFails(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	cfg := factWriteCfg("wiki/Home", "v1")
	cfg.Fact.EffectiveAt = "last tuesday"
	node := knowledgeWriteNode("w", cfg)
	_, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err == nil || !strings.Contains(err.Error(), "effectiveAt") || !strings.Contains(err.Error(), "RFC3339") {
		t.Fatalf("invalid effectiveAt must fail with the format named, got %v", err)
	}
	if count.calls != 0 {
		t.Fatalf("invalid effectiveAt must not open the store, opens=%d", count.calls)
	}
}

func TestKnowledgeWriteMissingAttemptFails(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	node := knowledgeWriteNode("w", entityWriteCfg("wiki/Home"))
	_, err := exec.Execute(context.Background(), node, NodeEnv{})
	if err == nil || !strings.Contains(err.Error(), "HARMOSTES_ATTEMPT") || !strings.Contains(err.Error(), "attempt-scoped") {
		t.Fatalf("missing Attempt must fail with the lineage reason, got %v", err)
	}
	if count.calls != 0 {
		t.Fatalf("missing Attempt must not open the store, opens=%d", count.calls)
	}
}

// --- the write ops, their outputs, references, and claim ---

func TestKnowledgeWriteUpsertEntityGreen(t *testing.T) {
	_, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	node := knowledgeWriteNode("import", entityWriteCfg("wiki/Home"))

	res, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err != nil || res.Status != StatusGreen {
		t.Fatalf("upsert-entity must go green: %v %+v", err, res)
	}
	if res.Outputs["scope"] != "wiki-harmostes" || res.Outputs["op"] != "upsert-entity" || res.Outputs["ref"] != "wiki/Home" {
		t.Errorf("outputs = %+v, want scope/op/ref", res.Outputs)
	}
	if len(res.Envelope.References) != 1 {
		t.Fatalf("references = %+v, want exactly one", res.Envelope.References)
	}
	want := v1alpha1.EvidenceReference{
		Binding: "wiki-harmostes", Kind: "knowledge-mutation", Identifier: "entity.upsert:wiki/Home",
	}
	if res.Envelope.References[0] != want {
		t.Errorf("reference = %+v, want %+v", res.Envelope.References[0], want)
	}
	if len(res.Envelope.Claims) != 1 {
		t.Fatalf("claims = %+v, want one", res.Envelope.Claims)
	}
	claim := res.Envelope.Claims[0]
	if claim.Type != v1alpha1.ClaimKnowledgeScopeMutated || claim.Binding != "wiki-harmostes" ||
		claim.TrustClass != v1alpha1.ClaimTrustValidated || claim.ExternalID != res.Envelope.References[0].Identifier {
		t.Errorf("claim = %+v, want scope-mutated validated with the reference's identifier", claim)
	}
	p := payloadMap(t, res)
	if p["scope"] != "wiki-harmostes" || p["op"] != "upsert-entity" || p["ref"] != "wiki/Home" ||
		p["attempt"] != "att-1" || p["node"] != "import" {
		t.Errorf("payload = %v, want the provenance triple + ref", p)
	}
	muts, ok := p["mutations"].([]any)
	if !ok || len(muts) != 1 || muts[0] != "entity.upsert:wiki/Home" {
		t.Errorf("payload mutations = %v, want [entity.upsert:wiki/Home]", p["mutations"])
	}
}

func TestKnowledgeWriteUpsertRelationGreen(t *testing.T) {
	_, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	// The store enforces referential integrity — seed both endpoints first.
	for _, id := range []string{"wiki/Home", "wiki/Architecture"} {
		if _, err := exec.Execute(context.Background(), knowledgeWriteNode("seed", entityWriteCfg(id)), writeEnv("att-1")); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	node := knowledgeWriteNode("link", KnowledgeWriteConfig{
		Scope: "wiki-harmostes",
		Op:    KnowledgeOpUpsertRelation,
		Relation: &KnowledgeRelation{
			From: "wiki/Home", To: "wiki/Architecture", Kind: "links-to",
		},
	})
	res, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err != nil || res.Status != StatusGreen {
		t.Fatalf("upsert-relation must go green: %v", err)
	}
	if res.Outputs["ref"] != "wiki/Home->wiki/Architecture:links-to" {
		t.Errorf("ref = %v, want the from->to:kind shape", res.Outputs["ref"])
	}
	if res.Envelope.References[0].Identifier != "relation.upsert:wiki/Home->wiki/Architecture:links-to" {
		t.Errorf("identifier = %q", res.Envelope.References[0].Identifier)
	}
}

// The identical re-import refreshes (action=refreshed, fact.refresh row)
// instead of appending — content-addressed InputSHA + the store's
// identical-candidate rule, end to end through the executor.
func TestKnowledgeWriteAddFactCreatedThenRefreshed(t *testing.T) {
	_, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	seed := knowledgeWriteNode("seed", entityWriteCfg("wiki/Home"))
	if _, err := exec.Execute(context.Background(), seed, writeEnv("att-1")); err != nil {
		t.Fatalf("seed entity: %v", err)
	}

	node := knowledgeWriteNode("fact", factWriteCfg("wiki/Home", "v1"))
	res, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err != nil || res.Status != StatusGreen {
		t.Fatalf("add-fact must go green: %v", err)
	}
	if res.Outputs["action"] != "created" || res.Outputs["rule"] != "no-conflict" || res.Outputs["status"] != "current" {
		t.Errorf("created outputs = %+v, want created/no-conflict/current", res.Outputs)
	}
	if res.Outputs["factId"].(int64) <= 0 {
		t.Errorf("factId = %v, want the store row id", res.Outputs["factId"])
	}
	if res.Envelope.References[0].Kind != "knowledge-mutation" || !strings.HasPrefix(res.Envelope.References[0].Identifier, "fact.add:") {
		t.Errorf("first reference = %+v, want fact.add:<id>", res.Envelope.References[0])
	}

	// Second identical write: refreshed, and the audit row is fact.refresh.
	res2, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err != nil || res2.Status != StatusGreen {
		t.Fatalf("identical re-write must go green: %v", err)
	}
	if res2.Outputs["action"] != "refreshed" {
		t.Errorf("second action = %v, want refreshed", res2.Outputs["action"])
	}
	var sawRefresh bool
	for _, ref := range res2.Envelope.References {
		if strings.HasPrefix(ref.Identifier, "fact.refresh:") {
			sawRefresh = true
		}
	}
	if !sawRefresh {
		t.Errorf("references = %+v, want fact.refresh:<id>", res2.Envelope.References)
	}
}

// Origin-rank supersede: the wiki fact outranks the enriched one; the
// store logs adjudicate.origin-rank and the executor surfaces it.
func TestKnowledgeWriteAddFactOriginRankSupersede(t *testing.T) {
	_, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	seed := knowledgeWriteNode("seed", entityWriteCfg("wiki/Cilium"))
	if _, err := exec.Execute(context.Background(), seed, writeEnv("att-1")); err != nil {
		t.Fatalf("seed entity: %v", err)
	}

	enriched := factWriteCfg("wiki/Cilium", "always")
	enriched.Fact.Origin = "enriched"
	enriched.Fact.SourceRef = "agent-enrich"
	if _, err := exec.Execute(context.Background(), knowledgeWriteNode("f1", enriched), writeEnv("att-1")); err != nil {
		t.Fatalf("enriched fact: %v", err)
	}

	wiki := factWriteCfg("wiki/Cilium", "never")
	wiki.Fact.SourceRef = "wiki/Cilium.md"
	res, err := exec.Execute(context.Background(), knowledgeWriteNode("f2", wiki), writeEnv("att-1"))
	if err != nil || res.Status != StatusGreen {
		t.Fatalf("wiki fact must go green: %v", err)
	}
	if res.Outputs["rule"] != "origin-rank" {
		t.Errorf("rule = %v, want origin-rank", res.Outputs["rule"])
	}
	sup, ok := res.Outputs["superseded"].([]int64)
	if !ok || len(sup) == 0 {
		t.Errorf("superseded = %+v, want the displaced fact's id", res.Outputs["superseded"])
	}
	sawAdjudication := false
	for _, ref := range res.Envelope.References {
		if ref.Identifier == "adjudicate.origin-rank:wiki/Cilium/status" {
			sawAdjudication = true
		}
	}
	if !sawAdjudication {
		t.Errorf("references = %+v, want adjudicate.origin-rank:wiki/Cilium/status", res.Envelope.References)
	}
}

// Retract logs the act even when nothing matched (n=0) — the audit row is
// the evidence, not the count.
func TestKnowledgeWriteRetractBySource(t *testing.T) {
	_, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	seed := knowledgeWriteNode("seed", entityWriteCfg("wiki/Gone"))
	if _, err := exec.Execute(context.Background(), seed, writeEnv("att-1")); err != nil {
		t.Fatalf("seed entity: %v", err)
	}

	retract := KnowledgeWriteConfig{
		Scope:     "wiki-harmostes",
		Op:        KnowledgeOpRetractBySource,
		SourceRef: "wiki/Gone.md",
	}
	res, err := exec.Execute(context.Background(), knowledgeWriteNode("retract", retract), writeEnv("att-1"))
	if err != nil || res.Status != StatusGreen {
		t.Fatalf("retract with zero matches must stay green (the act is logged): %v", err)
	}
	if res.Outputs["retracted"].(int64) != 0 {
		t.Errorf("retracted = %v, want 0", res.Outputs["retracted"])
	}
	if res.Envelope.References[0].Identifier != "fact.retract:wiki/Gone.md" {
		t.Errorf("identifier = %q, want fact.retract:wiki/Gone.md", res.Envelope.References[0].Identifier)
	}

	// And a retract with matches counts them.
	f1 := factWriteCfg("wiki/Gone", "v1")
	f1.Fact.SourceRef = "wiki/Gone.md"
	if _, err := exec.Execute(context.Background(), knowledgeWriteNode("f1", f1), writeEnv("att-1")); err != nil {
		t.Fatalf("fact: %v", err)
	}
	res2, err := exec.Execute(context.Background(), knowledgeWriteNode("retract2", retract), writeEnv("att-1"))
	if err != nil || res2.Status != StatusGreen {
		t.Fatalf("retract: %v", err)
	}
	if res2.Outputs["retracted"].(int64) != 1 {
		t.Errorf("retracted = %v, want 1", res2.Outputs["retracted"])
	}
}

// --- the provenance input hash ---

func inputSHAOf(t *testing.T, r NodeResult) string {
	t.Helper()
	p := payloadMap(t, r)
	sha, _ := p["inputSHA"].(string)
	if sha == "" {
		t.Fatalf("payload carries no inputSHA: %v", p)
	}
	return sha
}

func TestKnowledgeWriteInputSHAStableAndContentAddressed(t *testing.T) {
	_, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	node := knowledgeWriteNode("w", entityWriteCfg("wiki/Home"))

	// Default: sha256 hex — 64 hex chars.
	r1, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	sha1 := inputSHAOf(t, r1)
	if len(sha1) != 64 {
		t.Fatalf("inputSHA = %q, want 64-char sha256 hex", sha1)
	}
	if _, err := hex.DecodeString(sha1); err != nil {
		t.Fatalf("inputSHA is not hex: %v", err)
	}

	// Stable across identical runs (identical re-import ⇒ identical hash).
	r2, err := exec.Execute(context.Background(), node, writeEnv("att-2"))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got := inputSHAOf(t, r2); got != sha1 {
		t.Errorf("inputSHA drifted across identical runs: %q vs %q", got, sha1)
	}

	// Differs when a templated field resolves differently — and equals a
	// hand-verified canonical hash: {"op":...,"request":{...}} with the
	// resolved entity.
	tmpl := entityWriteCfg("wiki/Home")
	tmpl.Entity.ID = "{{ index (index .Nodes \"seed\") \"id\" }}"
	node3 := knowledgeWriteNode("w", tmpl)
	env := writeEnv("att-1")
	env.Inputs = map[string]NodeOutputs{"seed": {"id": "wiki/Other"}}
	r3, err := exec.Execute(context.Background(), node3, env)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	sha3 := inputSHAOf(t, r3)
	if sha3 == sha1 {
		t.Errorf("templated change must change the input hash")
	}
	seedJSON, _ := json.Marshal(struct {
		Op      string          `json:"op"`
		Request KnowledgeEntity `json:"request"`
	}{Op: "upsert-entity", Request: KnowledgeEntity{
		ID: "wiki/Other", Kind: "page", Name: "Home",
		Description: "The wiki root.", Attributes: map[string]string{"source": "wiki"},
	}})
	sum := sha256.Sum256(seedJSON)
	if want := hex.EncodeToString(sum[:]); sha3 != want {
		t.Errorf("inputSHA = %q, want canonical %q", sha3, want)
	}

	// Override wins when set.
	override := entityWriteCfg("wiki/Home")
	override.InputSHA = "blob-sha-1234"
	r4, err := exec.Execute(context.Background(), knowledgeWriteNode("w", override), writeEnv("att-1"))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got := inputSHAOf(t, r4); got != "blob-sha-1234" {
		t.Errorf("inputSHA = %q, want the override", got)
	}
}

// --- arming ---

func TestKnowledgeWriteArmsWorkflows(t *testing.T) {
	_, opener := newCountingOpener(t)
	kube := newFakeKubeClient()
	if err := kube.ApplyResource(context.Background(), "harmostes.dev/v1alpha1", "Workflow", "downstream-wf", "harmostes", nil); err != nil {
		t.Fatalf("seed workflow: %v", err)
	}
	exec := NewKnowledgeWriteExecutor(opener, kube)
	cfg := entityWriteCfg("wiki/Home")
	cfg.Arm = []string{"downstream-wf"}
	res, err := exec.Execute(context.Background(), knowledgeWriteNode("import", cfg), writeEnv("att-1"))
	if err != nil || res.Status != StatusGreen {
		t.Fatalf("arm must go green: %v", err)
	}
	key := kube.keyOf("harmostes.dev/v1alpha1", "Workflow", "harmostes", "downstream-wf")
	rev := kube.annotations[key][v1alpha1.TriggerRevisionAnnotation]
	// knowledge-<attempt>-<node>-<sha12>
	if !strings.HasPrefix(rev, "knowledge-att-1-import-") || len(rev) != len("knowledge-att-1-import-")+12 {
		t.Errorf("annotation = %q, want knowledge-att-1-import-<sha12>", rev)
	}
	if want := v1alpha1.KnowledgeTriggerRevision("att-1", "import", inputSHAOf(t, res)); rev != want {
		t.Errorf("annotation = %q, want %q", rev, want)
	}
}

func TestKnowledgeWriteArmMissingWorkflowFailsButKeepsEvidence(t *testing.T) {
	_, opener := newCountingOpener(t)
	kube := newFakeKubeClient() // no such Workflow
	exec := NewKnowledgeWriteExecutor(opener, kube)
	cfg := entityWriteCfg("wiki/Home")
	cfg.Arm = []string{"no-such-wf"}
	res, err := exec.Execute(context.Background(), knowledgeWriteNode("import", cfg), writeEnv("att-1"))
	if err == nil || res.Status != StatusFailed {
		t.Fatalf("arming a missing workflow must fail the node, got %v %+v", err, res)
	}
	if !strings.Contains(res.Feedback, "no-such-wf") || !strings.Contains(res.Feedback, "mutation committed") {
		t.Errorf("feedback = %q, want the committed-but-failed shape naming the workflow", res.Feedback)
	}
	// The mutation DID commit: the envelope with references still records it.
	if res.Envelope == nil || len(res.Envelope.References) == 0 {
		t.Fatalf("evidence must survive the arming failure: %+v", res.Envelope)
	}
	if res.Envelope.References[0].Identifier != "entity.upsert:wiki/Home" {
		t.Errorf("reference = %+v", res.Envelope.References[0])
	}
	// The retained Summary must not sound green: status.nodeResults keeps
	// the envelope, not Feedback — "arming failed" is what an operator
	// reading the attempt sees.
	if !strings.Contains(res.Envelope.Summary, "arming failed") {
		t.Errorf("envelope Summary = %q, want the honest 'mutation committed but arming failed' shape", res.Envelope.Summary)
	}
}

func TestKnowledgeWriteArmNilKubeFails(t *testing.T) {
	_, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	cfg := entityWriteCfg("wiki/Home")
	cfg.Arm = []string{"any-wf"}
	res, err := exec.Execute(context.Background(), knowledgeWriteNode("import", cfg), writeEnv("att-1"))
	if err == nil || res.Status != StatusFailed || !strings.Contains(res.Feedback, "arming requires a Kubernetes client") {
		t.Fatalf("nil kube with arm config must fail, got %v %q", err, res.Feedback)
	}
	if res.Envelope == nil || len(res.Envelope.References) == 0 {
		t.Fatalf("evidence must survive: %+v", res.Envelope)
	}
	if !strings.Contains(res.Envelope.Summary, "arming failed") {
		t.Errorf("envelope Summary = %q, want the honest 'mutation committed but arming failed' shape", res.Envelope.Summary)
	}
}

// --- resolved-empty config values: validate the RESOLVED strings ---

// TestKnowledgeWriteResolvedEmptyInputSHAFails (review fix 4): an InputSHA
// that is non-empty as written but template-resolves to "" must fail
// validation — silently falling back to the canonical-SHA default would
// break the evidence join's content address — and it must fail BEFORE the
// store is opened.
func TestKnowledgeWriteResolvedEmptyInputSHAFails(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	cfg := entityWriteCfg("wiki/Home")
	// The upstream node exists and its template executes cleanly — but the
	// "sha" output it names is an EMPTY string (a node that emitted the
	// key with no value). Resolves to "" without any template error: the
	// exact escape the raw != resolved check closes.
	cfg.InputSHA = "{{ .Nodes.seed.sha }}"
	node := knowledgeWriteNode("w", cfg)
	env := writeEnv("att-1")
	env.Inputs = map[string]NodeOutputs{"seed": {"id": "wiki/Other", "sha": ""}}
	_, err := exec.Execute(context.Background(), node, env)
	if err == nil || !strings.Contains(err.Error(), "inputSHA resolved to an empty value") {
		t.Fatalf("resolved-empty inputSHA must fail, got %v", err)
	}
	if count.calls != 0 {
		t.Fatalf("resolved-empty inputSHA must not open the store, opens=%d", count.calls)
	}
}

// TestKnowledgeWriteResolvedEmptyArmEntryFails (review fix 4): an Arm
// entry that resolves to "" arms nothing while the mutation reports
// green — refuse before any store work.
func TestKnowledgeWriteResolvedEmptyArmEntryFails(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	cfg := entityWriteCfg("wiki/Home")
	cfg.Arm = []string{""}
	node := knowledgeWriteNode("w", cfg)
	_, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err == nil || !strings.Contains(err.Error(), "arm entry resolved to an empty value") {
		t.Fatalf("resolved-empty arm entry must fail, got %v", err)
	}
	if count.calls != 0 {
		t.Fatalf("resolved-empty arm entry must not open the store, opens=%d", count.calls)
	}
}

// --- unresolved template output: refuse before the store is touched ---
//
// resolveTemplate has three failure outcomes beyond a clean resolve, and
// all three previously reached the durable store on a GREEN node: a parse
// or execution failure passes the ORIGINAL raw string through (raw "{{"
// remnant), and a reference to a missing node or output renders the
// literal "<no value>". The sweep in validateKnowledgeWrite (via
// checkResolved) refuses both, before the store is opened. The documented
// grammar {{ nodes.<id>.outputs.<name> }} resolves since #1083 (the
// resolver registers the `nodes` function) — its unresolved shapes fail
// exactly like the .Nodes form's.

// TestKnowledgeWriteDocumentedGrammarResolves: the DOCUMENTED grammar
// ({{ nodes.<id>.outputs.<name> }} — wiki Node-Type-Reference) resolves and
// the write commits green. Before #1083 this template failed to parse and
// the sweep refused it; the wiki-taught form was a lie to template authors.
func TestKnowledgeWriteDocumentedGrammarResolves(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	cfg := entityWriteCfg("wiki/Home")
	cfg.Entity.ID = "{{ nodes.seed.outputs.ref }}"
	node := knowledgeWriteNode("w", cfg)
	env := writeEnv("att-1")
	env.Inputs = map[string]NodeOutputs{"seed": {"ref": "wiki/Real"}}
	res, err := exec.Execute(context.Background(), node, env)
	if err != nil || res.Status != StatusGreen {
		t.Fatalf("documented-grammar template must resolve and commit, got %v %+v", err, res)
	}
	// The resolved ID is what the store keyed on — outputs and the evidence
	// reference both carry it.
	if res.Outputs["ref"] != "wiki/Real" {
		t.Fatalf("ref output = %v, want the resolved wiki/Real", res.Outputs["ref"])
	}
	if count.calls != 1 {
		t.Fatalf("resolved template must open the store exactly once, opens=%d", count.calls)
	}
}

// Read symmetry: the documented grammar resolves in read queries too —
// the search runs against the resolved string, not the raw remnant.
func TestKnowledgeReadDocumentedGrammarResolves(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeReadExecutor(opener)
	node := knowledgeReadNode("lookup", KnowledgeReadConfig{
		Scope: "wiki-harmostes",
		Op:    KnowledgeOpSearch,
		Query: "{{ nodes.x.outputs.q }}",
	})
	env := writeEnv("att-1")
	env.Inputs = map[string]NodeOutputs{"x": {"q": "Alpha"}}
	if _, err := exec.Execute(context.Background(), node, env); err != nil {
		t.Fatalf("documented-grammar read query must resolve and run, got %v", err)
	}
	if count.calls != 1 {
		t.Fatalf("resolved query must open the store exactly once, opens=%d", count.calls)
	}
}

// The unresolved shapes of the documented grammar still fail pre-open —
// unknown node/output render <no value>, and checkResolved refuses it
// exactly like the .Nodes form's unresolved shapes (the #1084 sweep).

// TestKnowledgeWriteUnresolvedTemplateNoValueFails: a missing node renders
// the literal "<no value>" — non-empty, so it passed every earlier guard
// and committed garbage. Now refused before the store opens.
func TestKnowledgeWriteUnresolvedTemplateNoValueFails(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	cfg := entityWriteCfg("wiki/Home")
	cfg.Entity.Name = "{{ .Nodes.missing.outputs.ref }}"
	node := knowledgeWriteNode("w", cfg)
	env := writeEnv("att-1")
	env.Inputs = map[string]NodeOutputs{"seed": {"ref": "wiki/Real"}}
	_, err := exec.Execute(context.Background(), node, env)
	if err == nil || !strings.Contains(err.Error(), "did not resolve to a concrete value") {
		t.Fatalf("rendered <no value> must fail, got %v", err)
	}
	if !strings.Contains(err.Error(), "<no value>") {
		t.Errorf("the <no value> render must be named in the error, got %q", err)
	}
	if count.calls != 0 {
		t.Fatalf("unresolved template must not open the store, opens=%d", count.calls)
	}
}

// TestKnowledgeWriteUnresolvedTemplateParseErrorFails: a malformed
// template fails to parse and passes through raw — the sweep catches the
// "{{" remnant the required-field checks let through.
func TestKnowledgeWriteUnresolvedTemplateParseErrorFails(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	cfg := entityWriteCfg("wiki/Home")
	cfg.Entity.Name = "{{ if .Broken"
	node := knowledgeWriteNode("w", cfg)
	_, err := exec.Execute(context.Background(), node, writeEnv("att-1"))
	if err == nil || !strings.Contains(err.Error(), "did not resolve to a concrete value") {
		t.Fatalf("parse-error template passthrough must fail, got %v", err)
	}
	if !strings.Contains(err.Error(), "{{") {
		t.Errorf("the raw template remnant must be named in the error, got %q", err)
	}
	if count.calls != 0 {
		t.Fatalf("unresolved template must not open the store, opens=%d", count.calls)
	}
}

// TestKnowledgeWriteFactPredicateUnresolvedTemplateFails: the sweep is not
// entity-only — a fact field carrying a rendered "<no value>" (an upstream
// output renamed → the key is gone) must fail before the store opens too.
func TestKnowledgeWriteFactPredicateUnresolvedTemplateFails(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	cfg := factWriteCfg("wiki/Home", "v1")
	cfg.Fact.Predicate = "{{ .Nodes.x.y }}"
	node := knowledgeWriteNode("w", cfg)
	env := writeEnv("att-1")
	env.Inputs = map[string]NodeOutputs{"x": {"renamed": "v"}}
	_, err := exec.Execute(context.Background(), node, env)
	if err == nil || !strings.Contains(err.Error(), "did not resolve to a concrete value") {
		t.Fatalf("unresolved fact predicate must fail, got %v", err)
	}
	if !strings.Contains(err.Error(), "<no value>") {
		t.Errorf("the <no value> render must be named in the error, got %q", err)
	}
	if count.calls != 0 {
		t.Fatalf("unresolved template must not open the store, opens=%d", count.calls)
	}
}

// TestKnowledgeWriteArmEntryUnresolvedTemplateFails: arming happens AFTER
// the mutation commits, so an unresolved arm entry must be refused in
// validation — reaching arming time would mean the store was already
// opened and the mutation committed.
func TestKnowledgeWriteArmEntryUnresolvedTemplateFails(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeWriteExecutor(opener, nil)
	cfg := entityWriteCfg("wiki/Home")
	cfg.Arm = []string{"{{ .Nodes.gone.outputs.name }}"}
	node := knowledgeWriteNode("w", cfg)
	env := writeEnv("att-1")
	env.Inputs = map[string]NodeOutputs{"seed": {"name": "Real"}}
	_, err := exec.Execute(context.Background(), node, env)
	if err == nil || !strings.Contains(err.Error(), "did not resolve to a concrete value") {
		t.Fatalf("unresolved arm entry must fail, got %v", err)
	}
	if !strings.Contains(err.Error(), "<no value>") {
		t.Errorf("the <no value> render must be named in the error, got %q", err)
	}
	if count.calls != 0 {
		t.Fatalf("unresolved arm entry must not open the store, opens=%d", count.calls)
	}
}

// TestKnowledgeReadUnresolvedTemplateQueryFails: read symmetry — an
// unresolved query (unknown node: renders <no value>) must fail before the
// store opens. Previously the search ran against the literal remnant and
// reported GREEN with wrong results.
func TestKnowledgeReadUnresolvedTemplateQueryFails(t *testing.T) {
	count, opener := newCountingOpener(t)
	exec := NewKnowledgeReadExecutor(opener)
	node := knowledgeReadNode("lookup", KnowledgeReadConfig{
		Scope: "wiki-harmostes",
		Op:    KnowledgeOpSearch,
		Query: "{{ nodes.absent.outputs.q }}",
	})
	env := writeEnv("att-1")
	env.Inputs = map[string]NodeOutputs{"x": {"q": "Alpha"}}
	_, err := exec.Execute(context.Background(), node, env)
	if err == nil || !strings.Contains(err.Error(), "did not resolve to a concrete value") {
		t.Fatalf("unresolved read query must fail, got %v", err)
	}
	if !strings.Contains(err.Error(), "<no value>") {
		t.Errorf("the unresolved shape must be named in the error (#1083: unknown nodes render <no value>), got %q", err)
	}
	if count.calls != 0 {
		t.Fatalf("unresolved query must not open the store, opens=%d", count.calls)
	}
}

// --- the read executor ---

func seedScopeViaWrites(t *testing.T, exec *KnowledgeWriteExecutor) {
	t.Helper()
	env := writeEnv("att-seed")
	for _, id := range []string{"wiki/Alpha", "wiki/Beta", "concept/attempt"} {
		cfg := KnowledgeWriteConfig{
			Scope: "wiki-harmostes",
			Op:    KnowledgeOpUpsertEntity,
			Entity: &KnowledgeEntity{
				ID: id, Kind: "page", Name: strings.TrimPrefix(id, "wiki/"),
				Description: id + " description",
			},
		}
		if _, err := exec.Execute(context.Background(), knowledgeWriteNode("seed-"+id, cfg), env); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
}

func TestKnowledgeReadSearch(t *testing.T) {
	wopener := KnowledgeDirOpener(t.TempDir())
	writer := NewKnowledgeWriteExecutor(wopener, nil)
	seedScopeViaWrites(t, writer)

	exec := NewKnowledgeReadExecutor(wopener)
	node := knowledgeReadNode("lookup", KnowledgeReadConfig{
		Scope: "wiki-harmostes",
		Op:    KnowledgeOpSearch,
		Query: "Alpha",
	})
	res, err := exec.Execute(context.Background(), node, NodeEnv{})
	if err != nil || res.Status != StatusGreen {
		t.Fatalf("search must go green: %v", err)
	}
	results, ok := res.Outputs["results"].([]map[string]any)
	if !ok || len(results) != 1 || results[0]["id"] != "wiki/Alpha" || results[0]["kind"] != "page" || results[0]["name"] != "Alpha" {
		t.Errorf("results = %+v, want exactly wiki/Alpha", res.Outputs["results"])
	}
	if res.Outputs["count"] != 1 {
		t.Errorf("count = %v, want 1", res.Outputs["count"])
	}
	// A read is not evidence: no claims, no references.
	if len(res.Envelope.Claims) != 0 || len(res.Envelope.References) != 0 {
		t.Errorf("read must carry no claims/references: %+v", res.Envelope)
	}
	p := payloadMap(t, res)
	if p["scope"] != "wiki-harmostes" || p["op"] != "search" || p["count"] != float64(1) {
		t.Errorf("payload = %v", p)
	}
}

func TestKnowledgeReadSearchLimitDefaultAndCap(t *testing.T) {
	wopener := KnowledgeDirOpener(t.TempDir())
	writer := NewKnowledgeWriteExecutor(wopener, nil)
	seedScopeViaWrites(t, writer) // 3 entities — default 20 must NOT be observable here…
	// …so seed a 4th scope worth: 30 entities in one more scope.

	// 55 entities: more than the 50 cap, so default (unset) returns 20 and
	// "limit 100" MUST return exactly 50 — a 30-entity seed would make the
	// cap assertion pass vacuously (all seeds fit under the cap).
	for i := 0; i < 55; i++ {
		cfg := KnowledgeWriteConfig{
			Scope: "bulk-scope",
			Op:    KnowledgeOpUpsertEntity,
			Entity: &KnowledgeEntity{
				ID: "wiki/Page" + strconv.Itoa(i), Kind: "page",
				Name: "Bulk", Description: "bulk entity for limit tests",
			},
		}
		if _, err := writer.Execute(context.Background(), knowledgeWriteNode("seed", cfg), writeEnv("att-seed")); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	exec := NewKnowledgeReadExecutor(wopener)

	res, err := exec.Execute(context.Background(), knowledgeReadNode("r", KnowledgeReadConfig{
		Scope: "bulk-scope", Op: KnowledgeOpSearch, Query: "bulk",
	}), NodeEnv{})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if got := res.Outputs["count"]; got != 20 {
		t.Errorf("default limit returned %v results, want 20", got)
	}

	res, err = exec.Execute(context.Background(), knowledgeReadNode("r", KnowledgeReadConfig{
		Scope: "bulk-scope", Op: KnowledgeOpSearch, Query: "bulk", Limit: "100",
	}), NodeEnv{})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if got := res.Outputs["count"]; got != 50 {
		t.Errorf("limit 100 on a 55-entity scope returned %v, want the hard cap 50", got)
	}

	res, err = exec.Execute(context.Background(), knowledgeReadNode("r", KnowledgeReadConfig{
		Scope: "bulk-scope", Op: KnowledgeOpSearch, Query: "bulk", Limit: "30",
	}), NodeEnv{})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if got := res.Outputs["count"]; got != 30 {
		t.Errorf("explicit limit 30 returned %v, want 30", got)
	}

	res, err = exec.Execute(context.Background(), knowledgeReadNode("r", KnowledgeReadConfig{
		Scope: "bulk-scope", Op: KnowledgeOpSearch, Query: "bulk", Limit: "0",
	}), NodeEnv{})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if got := res.Outputs["count"]; got != 20 {
		t.Errorf("limit 0 must fall back to the default, got %v", got)
	}
}

func TestKnowledgeReadEntityFoundAndMiss(t *testing.T) {
	wopener := KnowledgeDirOpener(t.TempDir())
	writer := NewKnowledgeWriteExecutor(wopener, nil)
	seedScopeViaWrites(t, writer)
	exec := NewKnowledgeReadExecutor(wopener)

	res, err := exec.Execute(context.Background(), knowledgeReadNode("dossier", KnowledgeReadConfig{
		Scope: "wiki-harmostes", Op: KnowledgeOpEntity, ID: "wiki/Alpha",
	}), NodeEnv{})
	if err != nil || res.Status != StatusGreen {
		t.Fatalf("entity hit must go green: %v", err)
	}
	if res.Outputs["found"] != true {
		t.Fatalf("found = %v, want true", res.Outputs["found"])
	}
	entity, _ := res.Outputs["entity"].(map[string]any)
	if entity["id"] != "wiki/Alpha" {
		t.Errorf("entity = %v", entity)
	}
	if _, ok := res.Outputs["relations"].([]map[string]any); !ok {
		t.Errorf("relations missing: %+v", res.Outputs)
	}
	if _, ok := res.Outputs["facts"].([]map[string]any); !ok {
		t.Errorf("facts missing: %+v", res.Outputs)
	}

	// The miss is GREEN with found=false — absence is a fact, not a fault.
	res, err = exec.Execute(context.Background(), knowledgeReadNode("dossier", KnowledgeReadConfig{
		Scope: "wiki-harmostes", Op: KnowledgeOpEntity, ID: "wiki/Missing",
	}), NodeEnv{})
	if err != nil || res.Status != StatusGreen {
		t.Fatalf("entity miss must stay green: %v %+v", err, res)
	}
	if res.Outputs["found"] != false {
		t.Errorf("found = %v, want false", res.Outputs["found"])
	}
}

// The dossier is bounded (knowledgeReadEntityMax): an entity with >100
// facts returns exactly 100 + factsTruncated=true — truncation is a
// flag, never silence. A small subject reports both flags false. Facts
// keep ALL statuses: the seed carries distinct effectiveAt stamps, so
// the conflict policy supersedes every older fact (recency within one
// class) and the over-100 read necessarily returns non-current rows.
func TestKnowledgeReadEntityDossierTruncation(t *testing.T) {
	wopener := KnowledgeDirOpener(t.TempDir())
	writer := NewKnowledgeWriteExecutor(wopener, nil)
	// The dossier reads require the ENTITY to exist — seed it, then the
	// >100 facts that force the cap.
	if _, err := writer.Execute(context.Background(), knowledgeWriteNode("seed-entity", entityWriteCfg("wiki/Chatty")), writeEnv("att-seed")); err != nil {
		t.Fatalf("seed entity: %v", err)
	}
	for i := 0; i < 105; i++ {
		cfg := factWriteCfg("wiki/Chatty", "observation "+strconv.Itoa(i))
		cfg.Fact.SourceRef = "wiki/Home.md#" + strconv.Itoa(i)
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Hour)
		cfg.Fact.EffectiveAt = at.Format(time.RFC3339)
		if _, err := writer.Execute(context.Background(), knowledgeWriteNode("seed", cfg), writeEnv("att-seed")); err != nil {
			t.Fatalf("seed fact %d: %v", i, err)
		}
	}
	exec := NewKnowledgeReadExecutor(wopener)
	small := entityWriteCfg("wiki/Small")
	if _, err := writer.Execute(context.Background(), knowledgeWriteNode("seed-small", small), writeEnv("att-seed")); err != nil {
		t.Fatalf("seed small subject: %v", err)
	}

	res, err := exec.Execute(context.Background(), knowledgeReadNode("dossier", KnowledgeReadConfig{
		Scope: "wiki-harmostes", Op: KnowledgeOpEntity, ID: "wiki/Chatty",
	}), NodeEnv{})
	if err != nil || res.Status != StatusGreen {
		t.Fatalf("over-cap dossier must stay green: %v %+v", err, res)
	}
	facts, ok := res.Outputs["facts"].([]map[string]any)
	if !ok {
		t.Fatalf("facts = %T, want []map[string]any", res.Outputs["facts"])
	}
	if len(facts) != 100 {
		t.Errorf("facts = %d, want the knowledgeReadEntityMax cap 100", len(facts))
	}
	if res.Outputs["factsTruncated"] != true {
		t.Errorf("factsTruncated = %v, want true (105 facts cut to 100)", res.Outputs["factsTruncated"])
	}
	if res.Outputs["relationsTruncated"] != false {
		t.Errorf("relationsTruncated = %v, want false (no relations seeded)", res.Outputs["relationsTruncated"])
	}
	statuses := map[string]bool{}
	for _, f := range facts {
		statuses[f["status"].(string)] = true
	}
	if !statuses[string(model.StatusSuperseded)] {
		t.Errorf("facts lost non-current statuses: %v — the dossier must surface ALL statuses", statuses)
	}

	// A small subject reports both truncation flags false.
	res, err = exec.Execute(context.Background(), knowledgeReadNode("dossier", KnowledgeReadConfig{
		Scope: "wiki-harmostes", Op: KnowledgeOpEntity, ID: "wiki/Small",
	}), NodeEnv{})
	if err != nil {
		t.Fatalf("small dossier: %v", err)
	}
	if res.Outputs["found"] != true {
		t.Fatalf("found = %v, want true (seeded above)", res.Outputs["found"])
	}
	if res.Outputs["factsTruncated"] != false || res.Outputs["relationsTruncated"] != false {
		t.Errorf("small subject truncation flags = %v/%v, want false/false",
			res.Outputs["factsTruncated"], res.Outputs["relationsTruncated"])
	}
}

func TestKnowledgeReadStats(t *testing.T) {
	wopener := KnowledgeDirOpener(t.TempDir())
	writer := NewKnowledgeWriteExecutor(wopener, nil)
	seedScopeViaWrites(t, writer)
	exec := NewKnowledgeReadExecutor(wopener)

	res, err := exec.Execute(context.Background(), knowledgeReadNode("stats", KnowledgeReadConfig{
		Scope: "wiki-harmostes", Op: KnowledgeOpStats,
	}), NodeEnv{})
	if err != nil || res.Status != StatusGreen {
		t.Fatalf("stats must go green: %v", err)
	}
	for _, key := range []string{"entities", "relations", "factsCurrent", "factsSuperseded",
		"factsConflicting", "factsRetracted", "decisionRecords", "mutations"} {
		if _, ok := res.Outputs[key]; !ok {
			t.Errorf("stats output %q missing: %+v", key, res.Outputs)
		}
	}
	if res.Outputs["entities"].(int64) != 3 {
		t.Errorf("entities = %v, want 3", res.Outputs["entities"])
	}
	if res.Outputs["mutations"].(int64) != 3 {
		t.Errorf("mutations = %v, want 3", res.Outputs["mutations"])
	}
}

func TestKnowledgeReadValidationFails(t *testing.T) {
	wopener := KnowledgeDirOpener(t.TempDir())
	exec := NewKnowledgeReadExecutor(wopener)
	cases := []struct {
		name string
		cfg  KnowledgeReadConfig
		want string
	}{
		{"no scope", KnowledgeReadConfig{Op: KnowledgeOpStats}, "scope is required"},
		{"unknown op", KnowledgeReadConfig{Scope: "s", Op: "delete"}, `unknown op "delete"`},
		{"search without query", KnowledgeReadConfig{Scope: "s", Op: KnowledgeOpSearch}, "search requires query"},
		{"entity without id", KnowledgeReadConfig{Scope: "s", Op: KnowledgeOpEntity}, "entity requires id"},
		{"bad limit", KnowledgeReadConfig{Scope: "s", Op: KnowledgeOpSearch, Query: "q", Limit: "many"}, "integer required"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := exec.Execute(context.Background(), knowledgeReadNode("r", tt.cfg), NodeEnv{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestKnowledgeReadNilOpener(t *testing.T) {
	exec := NewKnowledgeReadExecutor(nil)
	node := knowledgeReadNode("r", KnowledgeReadConfig{Scope: "s", Op: KnowledgeOpStats})
	_, err := exec.Execute(context.Background(), node, NodeEnv{})
	if err == nil || !strings.Contains(err.Error(), "HARMOSTES_KNOWLEDGE_DIR") {
		t.Fatalf("nil opener must fail with the operator instruction, got %v", err)
	}
}
