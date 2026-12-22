// Registry: the tracked surface contract (issue #996 arc 2, ADR-0025).
//
// The harmostes API surface is CRD-shaped — every resource the scheme
// registers (api/v1alpha1.addKnownTypes) is an "endpoint" in the
// Kubernetes-native sense, and every Capability here is its surface
// operation. This table is the SINGLE SOURCE the CLI help text, the CLI
// verb validation, and the MCP tool registration generate from; nothing
// hand-copies it.
//
// Hand-in-hand is enforced by tests, not hope:
//   - internal/ops/registry_test.go proves scheme ↔ registry coherence:
//     a resource added to addKnownTypes WITHOUT a Capability here turns
//     the suite red (generative residue — implement the verbs or declare
//     the resource NotSurfaced with a reason, deliberately).
//   - cmd/harmostes tests prove MCP tools == registry and CLI dispatch ==
//     registry, so the two transports cannot drift from the table.
package ops

// Capability is one surface operation: one resource, one verb.
type Capability struct {
	// Resource is the CRD kind exactly as api/v1alpha1 registers it
	// (e.g. "WorkflowTemplate") — the tracking key against the scheme.
	Resource string
	// Noun is the CLI/MCP word for the resource (e.g. "template"). One
	// resource, one noun; the noun list IS the CLI's top-level commands.
	Noun string
	// Verb is the operation: list | get are the floor every resource
	// carries; resource-specific verbs (trigger, logs, wait) extend.
	Verb string
	// Args is the human argument spec for help text ("<name>", "" for
	// argument-less verbs).
	Args string
	// Summary is the one-line description in help and MCP tool listings.
	Summary string
}

// MCPTool is the generated MCP tool name for a capability: noun_verb.
func (c Capability) MCPTool() string { return c.Noun + "_" + c.Verb }

// CLIPath is the generated CLI invocation path: "noun verb".
func (c Capability) CLIPath() string { return c.Noun + " " + c.Verb }

// capabilities is the tracked surface. Order is stable (help text and
// docs render from it — never sort this away).
var capabilities = []Capability{
	// Workflow — instances (what runs)
	{Resource: "Workflow", Noun: "workflow", Verb: "list", Args: "",
		Summary: "all workflows in the namespace (gate, trigger-pending, age)"},
	{Resource: "Workflow", Noun: "workflow", Verb: "get", Args: "<name>",
		Summary: "one workflow's status — gate, message, trigger pending vs consumed"},
	{Resource: "Workflow", Noun: "workflow", Verb: "trigger", Args: "<name>",
		Summary: "arm a manual trigger (the controller consumes the revision and wakes)"},

	// Attempt — the canonical history (ADR-0005)
	{Resource: "Attempt", Noun: "attempt", Verb: "list", Args: "[workflow]",
		Summary: "attempts, newest activity first (phase, objective, total runs)"},
	{Resource: "Attempt", Noun: "attempt", Verb: "get", Args: "<name>",
		Summary: "recorded runs + node-result envelopes (the CR ledger tail)"},
	{Resource: "Attempt", Noun: "attempt", Verb: "logs", Args: "<attempt> <run>",
		Summary: "a run's log tail; recycled pods point at the session store"},
	{Resource: "Attempt", Noun: "attempt", Verb: "wait", Args: "<name>",
		Summary: "block until the attempt is terminal (validated|superseded|failed)"},

	// WorkflowTemplate — what can run
	{Resource: "WorkflowTemplate", Noun: "template", Verb: "list", Args: "",
		Summary: "templates: description, prepare/agent/deploy identity"},
	{Resource: "WorkflowTemplate", Noun: "template", Verb: "get", Args: "<name>",
		Summary: "one template: description + declared scope params"},

	// KnowledgeScope — the store domain (ADR-0028 §4, KS-8): SHA-pinned
	// code-graph queries. Scopes are filesystem state, not CRs — declared
	// in nonCRDResources below (visible, reasoned, reviewable).
	{Resource: "KnowledgeScope", Noun: "graph", Verb: "query", Args: "<repo> <sha> [op]",
		Summary: "SHA-pinned code-graph query over the Knowledge Store (overview|entity|search|routes|deps)"},
	{Resource: "KnowledgeScope", Noun: "graph", Verb: "context", Args: "<repo> <sha> <target>",
		Summary: "bounded neighbourhood dossier: subject + neighbours grouped by (direction, kind) inside a character budget"},
	{Resource: "KnowledgeScope", Noun: "graph", Verb: "diff", Args: "<repo> <shaA> <shaB>",
		Summary: "revision-to-revision set difference of one repo's code graph (added/removed entities + edges)"},
	{Resource: "KnowledgeScope", Noun: "graph", Verb: "gc", Args: "",
		Summary: "retention pass: keep the newest N scopes per repo (--keep N required, --repo filter, --dry-run plan only)"},
	{Resource: "KnowledgeScope", Noun: "graph", Verb: "status", Args: "<repo>",
		Summary: "what is ingested for a repo (revisions, counts, import age) + the code-graph workflows watching it"},

	// ConnectionProfile — external system bindings (hosts + auth transports)
	{Resource: "ConnectionProfile", Noun: "connectionprofile", Verb: "list", Args: "",
		Summary: "external system profiles: host family, API/web base URL, auth transport"},
	{Resource: "ConnectionProfile", Noun: "connectionprofile", Verb: "get", Args: "<name>",
		Summary: "one profile in full (credentials stay in the secret store, never here)"},

	// AgentProfile — the fleet's agent environment (harness, extensions, models)
	{Resource: "AgentProfile", Noun: "agentprofile", Verb: "list", Args: "",
		Summary: "agent profiles: pinned harness, universal extensions, model windows"},
	{Resource: "AgentProfile", Noun: "agentprofile", Verb: "get", Args: "<name>",
		Summary: "one profile in full"},
}

// Capabilities returns the tracked surface (callers must not mutate).
func Capabilities() []Capability { return capabilities }

// Nouns returns the distinct CLI top-level commands, in registry order.
func Nouns() []string {
	seen := map[string]bool{}
	out := []string{}
	for _, c := range capabilities {
		if !seen[c.Noun] {
			seen[c.Noun] = true
			out = append(out, c.Noun)
		}
	}
	return out
}

// VerbsFor returns a noun's verbs in registry order.
func VerbsFor(noun string) []string {
	out := []string{}
	for _, c := range capabilities {
		if c.Noun == noun {
			out = append(out, c.Verb)
		}
	}
	return out
}

// Lookup finds the capability for a noun+verb.
func Lookup(noun, verb string) (Capability, bool) {
	for _, c := range capabilities {
		if c.Noun == noun && c.Verb == verb {
			return c, true
		}
	}
	return Capability{}, false
}

// HelpLines renders the generated command list for usage text: one line
// per noun with its verbs — the structure IS the registry.
func HelpLines() []string {
	perNoun := map[string][]string{}
	for _, c := range capabilities {
		perNoun[c.Noun] = append(perNoun[c.Noun], c.Verb)
	}
	out := []string{}
	for _, n := range Nouns() {
		verbs := perNoun[n]
		line := n + " " + verbs[0]
		for _, v := range verbs[1:] {
			line += "|" + v
		}
		out = append(out, line)
	}
	return out
}

// NotSurfaced declares scheme resources that deliberately carry no
// surface — the conformance gate's only escape hatch (#1012, ADR-0025).
// Key is the CRD Kind exactly as api/v1alpha1 registers it; value is
// the reason, naming the PR that reviewed the decision. The gate checks
// every declaration bidirectionally: a Kind the scheme does not
// register is red (stale), and so is a declaration on a resource that
// has capabilities (contradiction) or one without a reason (invisible
// decision). Deliberate, visible, reviewable — never a silent skip.
// Today the table is empty: every registered resource is surfaced.
var NotSurfaced = map[string]string{}

// nonCRDResources declares registry-tracked resources that are NOT
// scheme kinds — the mirror image of NotSurfaced. The store domain
// (ADR-0028) is filesystem state: capabilities over Knowledge Scopes are
// surface operations like any other (the CLI, MCP, and docs generate
// from this one table), but no CRD backs them yet. The declaration is a
// reasoned, visible decision — same discipline as NotSurfaced — and it
// goes STALE-RED the day the kind joins the scheme (the declaration must
// then be removed and the capabilities stand on their own).
var nonCRDResources = map[string]string{
	"KnowledgeScope": "store domain is filesystem-scoped (ADR-0028 §2); graph query serves it registry-tracked — the KnowledgeScope CRD lands with the ACL/status work item (#1076)",
}
