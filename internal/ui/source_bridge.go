package ui

// The MR round-trip bridge (ADR-0012 §5, #420): templates are never mutated
// in-cluster. An inspector/Workflow-Code edit leaves the template detail
// page as a PROPOSAL — the server performs a surgical, structure-preserving
// values edit on the template's git source file, commits it to a working
// branch, and opens an MR/PR. Flux reconciliation (chart release) stays the
// delivery path; the template-history recorder then records what landed.
//
// Security posture:
//   - the source token is a server-side env (ExternalSecret); it is never
//     rendered into any page, fragment, or error message;
//   - the write gate is the same mayWrite chain as every mutating route;
//   - the values edit is structural (yaml.Node): everything except the one
//     workflowTemplates.<name> key is preserved byte-for-byte in spirit —
//     comments, ordering, and quoting survive, so review diffs show only
//     the template.
//
// Two hosts are implemented because those are the two real sources
// (kernel chart on GitHub, k8s-config overrides on GitLab); the client
// surface is deliberately tiny (branch, commit, MR) so adding a host is
// ~40 lines, and the REST calls stay raw net/http — no SDK dependency.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	goyaml "gopkg.in/yaml.v3"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/graph"
)

// TemplateSource describes where the environment's template values live.
// One environment, one source: the file this environment's HelmRelease
// draws workflowTemplates values from (dev = kernel chart values, prod =
// whatever its pinned release overrides).
type TemplateSource struct {
	Host       string `json:"host"`       // "github" | "gitlab"
	Owner      string `json:"owner"`      // repo owner or namespace
	Repo       string `json:"repo"`       // repository name
	BaseBranch string `json:"baseBranch"` // the branch MRs target
	Path       string `json:"path"`       // values file inside the repo
	ValuesKey  string `json:"valuesKey"`  // top-level key holding templates ("workflowTemplates")
	APIBase    string `json:"apiBase"`    // override the REST root (self-hosted hosts); empty = host default
}

// ParseTemplateSource decodes the HARMOSTES_TEMPLATE_SOURCE env JSON.
// An empty/unset value means "no source configured" — the propose surface
// degrades to absent, never to an error page.
func ParseTemplateSource(raw string) (*TemplateSource, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var ts TemplateSource
	if err := json.Unmarshal([]byte(raw), &ts); err != nil {
		return nil, fmt.Errorf("parse template source: %w", err)
	}
	if ts.Host == "" || ts.Owner == "" || ts.Repo == "" {
		return nil, fmt.Errorf("template source needs host, owner and repo")
	}
	// Path and valuesKey are the VALUES-MODE shape (splice into a values
	// file). Empty valuesKey means DOCUMENT-MODE transport: the repo root,
	// per-template layout templates/<name>/ — the new-file authoring target
	// (#1087) and the shape every template declares in spec.source since the
	// monorepo. Both shapes parse; each surface names which it needs.
	if ts.BaseBranch == "" {
		ts.BaseBranch = "main"
	}
	return &ts, nil
}

// SetTemplateSource wires the configured source (server tests use this).
func (s *Server) SetTemplateSource(ts *TemplateSource) { s.templateSource = ts }

// SetSourceToken wires the forge token (branch + MR creation only). It is
// injected by the chart from an ExternalSecret and held server-side only —
// never logged, never rendered, never sent to any client.
func (s *Server) SetSourceToken(token string) { s.sourceToken = token }

// SourceTokenEnv names the env the main binary reads the token from.
const SourceTokenEnv = "HARMOSTES_TEMPLATE_SOURCE_TOKEN"

// proposeRequest is the JSON body the template page posts: the island's
// current document (same shape templateYAML renders), plus any payload file
// edits riding the same proposal (#1077 slice 3c), plus the editor's Base
// Revision (#1113): the forge blob SHAs of the files it was composed
// against and, on a conflict, the chosen resolution.
type proposeRequest struct {
	Document     string               `json:"document"`
	PayloadFiles []proposePayloadFile `json:"payloadFiles"`
	// BaseSHA is the forge blob SHA of the template document the editor
	// loaded (its Base Revision). Empty = no base recorded (a degraded page
	// or a legacy client) — the conflict check is skipped.
	BaseSHA string `json:"baseSha,omitempty"`
	// BaseDocument is the document the editor started from (the page's
	// rendered copy). Re-apply computes the user's path-addressed edits
	// (BaseDocument → Document) from it and applies them onto the new file.
	BaseDocument string `json:"baseDocument,omitempty"`
	// Resolve is the conflict resolution: "" = detect only (409 on a moved
	// file), "reapply" = splice the user's edits onto the new file (the
	// default resolution), "force" = apply the whole document anyway
	// (accepts the silent merge).
	Resolve string `json:"resolve,omitempty"`
}

// proposePayloadFile is one payload edit: path whitelisted (payloadPathOk),
// content committed verbatim in the same tree-commit as the document splice.
// BaseSHA carries the file's Base Revision for updates (empty = no base
// recorded); creations assert absence by Create=true.
type proposePayloadFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Create  bool   `json:"create"`
	BaseSHA string `json:"baseSha,omitempty"`
}

// Per-file statuses of the Base Revision check (#1113).
const (
	conflictStatusOK      = "ok"
	conflictStatusChanged = "changed"
	conflictStatusExists  = "exists"
	conflictStatusMissing = "missing"
)

// conflictFile is one file's entry in a Base Revision conflict report:
// the per-file status plus the current-vs-base diff lines for a moved file.
type conflictFile struct {
	Path       string     `json:"path"`
	Status     string     `json:"status"`
	BaseSHA    string     `json:"baseSha,omitempty"`
	CurrentSHA string     `json:"currentSha,omitempty"`
	Diff       []diffLine `json:"diff,omitempty"`
}

// conflictResponse is the 409 JSON body when the source moved under the
// editor: the stale files named per-file with the structured document diff
// (yamldiff.go) of current-vs-base.
type conflictResponse struct {
	Conflict bool           `json:"conflict"`
	Message  string         `json:"message"`
	Files    []conflictFile `json:"files"`
}

// proposeResponse carries the created MR/PR — the page links to it.
type proposeResponse struct {
	URL    string `json:"url"`
	Branch string `json:"branch"`
}

// sourceSummary is the detail-page's view of the configured source.
type sourceSummary struct {
	Configured bool
	Label      string // "github:tibrezus/harmostes · chart/values.yaml"
}

func sourceSummaryOf(ts *TemplateSource) *sourceSummary {
	if ts == nil {
		return nil
	}
	label := ts.Host + ":" + ts.Owner + "/" + ts.Repo
	if ts.Path != "" {
		label += " · " + ts.Path
	}
	return &sourceSummary{
		Configured: true,
		Label:      label,
	}
}

// handleTemplatePropose POSTs an edited document to the template's git
// source as a branch + MR. Guard order mirrors the lifecycle routes:
// identity gate first, then validation, then the forge calls.
func (s *Server) handleTemplatePropose(w http.ResponseWriter, r *http.Request) {
	id := identityFromContext(r.Context())
	if !s.mayWrite(id) {
		s.renderErrorStatus(w, r, http.StatusForbidden, "You do not have write access — template changes are proposed via MR by writers only")
		return
	}
	var req proposeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Document) == "" {
		s.renderErrorStatus(w, r, http.StatusBadRequest, "A document is required (JSON body {document: <yaml>} )")
		return
	}

	// Payload paths are refused at the door — every one of them, before any
	// forge mutation (the write half of the drawer's read whitelist).
	for _, pf := range req.PayloadFiles {
		if !payloadPathOk(pf.Path) {
			s.renderErrorStatus(w, r, http.StatusBadRequest,
				fmt.Sprintf("payload file path %q must stay under tasks/ or plugins/", pf.Path))
			return
		}
	}

	// The document must be the real thing: parse through the same typed
	// shape the page renders from (sigsyaml — the JSON-tag projection the
	// page marshals from), name pinned to the URL's template.
	var doc templateDocument
	if err := sigsyaml.Unmarshal([]byte(req.Document), &doc); err != nil {
		s.renderErrorStatus(w, r, http.StatusBadRequest, "Document is not valid YAML: "+err.Error())
		return
	}
	name := r.PathValue("name")
	if doc.Kind != "WorkflowTemplate" || doc.APIVersion != v1alpha1.SchemeGroupVersion.Identifier() {
		s.renderErrorStatus(w, r, http.StatusBadRequest, "Document must be a WorkflowTemplate ("+v1alpha1.SchemeGroupVersion.Identifier()+")")
		return
	}
	if doc.Metadata.Name != name {
		s.renderErrorStatus(w, r, http.StatusBadRequest,
			fmt.Sprintf("Document names %q but this is %q's page — templates are proposed one page at a time", doc.Metadata.Name, name))
		return
	}

	// The spec must compile: an MR that would never reconcile helps nobody.
	// One compiler, one defaults policy — the same graph.CompileTemplate the
	// projections and the controller use.
	graph.CompileTemplate(&v1alpha1.WorkflowTemplate{Spec: doc.Spec})

	// Target resolution (three-tier 1c): the template's OWN repo when its
	// live CR declares spec.source (the cluster's CR is authoritative — a
	// proposal cannot move its own target mid-flight), else the
	// environment-level source. Document mode commits the whole template
	// file; values mode splices the shared values map.
	var liveSpec *v1alpha1.TemplateSourceSpec
	var live v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(r.Context(), client.ObjectKey{Namespace: s.namespace, Name: name}, &live); err == nil {
		liveSpec = live.Spec.Source
	}
	ts, documentMode, err := templateSourceOf(s.templateSource, liveSpec)
	if err != nil {
		code := http.StatusNotImplemented
		if liveSpec != nil {
			code = http.StatusConflict // a DECLARED source that cannot serve is the template's defect
		}
		s.renderErrorStatus(w, r, code, err.Error())
		return
	}

	ctx := r.Context()
	forge := s.forgeFor(ts, s.sourceToken)

	baseSHA, err := forge.branchHead(ctx, ts.BaseBranch)
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot read "+ts.Host+" source: "+err.Error())
		return
	}
	blobSHA, currentRaw, err := forge.getFile(ctx, ts.Path, ts.BaseBranch)
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot read "+ts.Path+" on "+ts.Host+": "+err.Error())
		return
	}

	var currentSpec v1alpha1.WorkflowTemplateSpec
	var rootPath []string
	if documentMode {
		// The declared file must hold THIS template — committing template A
		// over template B's file would corrupt the repo silently.
		var current templateDocument
		if err := sigsyaml.Unmarshal(currentRaw, &current); err != nil || current.Metadata.Name != name {
			s.renderErrorStatus(w, r, http.StatusConflict,
				fmt.Sprintf("The declared source file %s does not hold template %q — the source has drifted; reconcile first", ts.Path, name))
			return
		}
		currentSpec, rootPath = current.Spec, []string{"spec"}
	} else {
		spec, specErr := currentValuesSpec(string(currentRaw), ts.ValuesKey, name)
		if specErr != nil {
			s.renderErrorStatus(w, r, http.StatusConflict, specErr.Error())
			return
		}
		currentSpec, rootPath = spec, []string{ts.ValuesKey, name}
	}

	// ── Base Revision gate (#1113) ─────────────────────────────────────
	// The editor recorded the forge blob SHAs it loaded (Base Revision).
	// Any file that moved since is a conflict: the whole propose fails with
	// a per-file report (no partial commits) unless the caller chose a
	// resolution. Cluster-native saves never come here — the apiserver's
	// resourceVersion guards those CR writes (see template_save.go).
	resolve := strings.TrimSpace(req.Resolve)
	if resolve != "" && resolve != "reapply" && resolve != "force" {
		s.renderErrorStatus(w, r, http.StatusBadRequest, "resolve must be \"reapply\" or \"force\"")
		return
	}
	report := []conflictFile{{
		Path: ts.Path, Status: conflictStatusOK,
		BaseSHA: req.BaseSHA, CurrentSHA: blobSHA,
	}}
	docMoved := req.BaseSHA != "" && req.BaseSHA != blobSHA
	if docMoved {
		report[0].Status = conflictStatusChanged
	}
	// Payload files are checked per file: a create's base is ABSENCE (the
	// target must not exist), an update's base is its blob SHA (when
	// recorded). Each entry rides the report either way (per-file status).
	type payloadState struct {
		pf         proposePayloadFile
		currentRaw []byte
	}
	payloadStates := make([]payloadState, 0, len(req.PayloadFiles))
	for _, pf := range req.PayloadFiles {
		cf := conflictFile{Path: pf.Path, BaseSHA: pf.BaseSHA, Status: conflictStatusOK}
		curSHA, curRaw, gerr := forge.getFile(ctx, pf.Path, ts.BaseBranch)
		switch {
		case pf.Create:
			if gerr == nil {
				cf.Status = conflictStatusExists
				cf.CurrentSHA = curSHA
				payloadStates = append(payloadStates, payloadState{pf: pf, currentRaw: curRaw})
			} else if !forgeMissing(gerr) {
				s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot read "+pf.Path+" on "+ts.Host+": "+gerr.Error())
				return
			}
		default:
			if forgeMissing(gerr) {
				cf.Status = conflictStatusMissing
			} else if gerr != nil {
				s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot read "+pf.Path+" on "+ts.Host+": "+gerr.Error())
				return
			} else {
				cf.CurrentSHA = curSHA
				if pf.BaseSHA != "" && curSHA != pf.BaseSHA {
					cf.Status = conflictStatusChanged
				}
				payloadStates = append(payloadStates, payloadState{pf: pf, currentRaw: curRaw})
			}
		}
		report = append(report, cf)
	}
	conflict := false
	for _, cf := range report {
		if cf.Status != conflictStatusOK {
			conflict = true
			break
		}
	}
	if conflict && resolve == "" {
		// Current-vs-base diff for every moved file, best effort: the
		// conflict itself (per-file status + SHAs) never depends on the
		// old blob still being fetchable.
		if docMoved {
			report[0].Diff = docConflictDiff(ctx, forge, documentMode, ts.ValuesKey, name, req.BaseSHA, currentSpec)
		}
		for i := range payloadStates {
			if report[i+1].Status != conflictStatusChanged {
				continue
			}
			baseRaw, berr := forge.getBlob(ctx, payloadStates[i].pf.BaseSHA)
			if berr != nil {
				continue
			}
			report[i+1].Diff = lineDiff(string(baseRaw), string(payloadStates[i].currentRaw))
		}
		stale := make([]string, 0, len(report))
		for _, cf := range report {
			if cf.Status != conflictStatusOK {
				stale = append(stale, cf.Path)
			}
		}
		msg := fmt.Sprintf("The source moved since this page loaded — %s changed on the base branch; re-apply your edits onto the new file or force the proposal", strings.Join(stale, ", "))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(conflictResponse{Conflict: true, Message: msg, Files: report})
		return
	}

	// The splice base: normal/force diff the CURRENT file's spec against
	// the proposal (the pre-#1113 engine; Force is exactly this against the
	// moved file). Re-apply diffs the BASE document against the proposal —
	// the user's path-addressed edits — and applies those patches onto the
	// new file, so upstream changes to untouched paths survive.
	baseSpec := currentSpec
	if resolve == "reapply" {
		if strings.TrimSpace(req.BaseDocument) == "" {
			s.renderErrorStatus(w, r, http.StatusBadRequest, "resolve=reapply requires baseDocument — the document the editor started from (the patch base for re-applying the edits)")
			return
		}
		var baseDoc templateDocument
		if err := sigsyaml.Unmarshal([]byte(req.BaseDocument), &baseDoc); err != nil || baseDoc.Kind != "WorkflowTemplate" || baseDoc.Metadata.Name != name {
			s.renderErrorStatus(w, r, http.StatusBadRequest, "baseDocument is not this template's document — the editor must send the document it was rendered from")
			return
		}
		baseSpec = baseDoc.Spec
	}

	updated, patches, err := proposalSplice(string(currentRaw), rootPath, baseSpec, doc.Spec)
	if len(patches) == 0 {
		s.renderErrorStatus(w, r, http.StatusBadRequest, "The document is identical to the committed template — nothing to propose")
		return
	}
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusConflict, err.Error())
		return
	}
	// The MR body diff shows what the commit ACTUALLY changes: the current
	// file's spec against the spliced result (for Force/normal that is the
	// proposed document; for Re-apply it is the merged result, whose
	// untouched upstream paths are not the proposed document's values).
	newSpec := doc.Spec
	if merged, serr := specOfUpdated(updated, documentMode, ts.ValuesKey, name); serr == nil {
		newSpec = merged
	}
	oldSpecYAML, newSpecYAML := canonicalSpecYAML(currentSpec), canonicalSpecYAML(newSpec)

	branch := fmt.Sprintf("harmostes-ui/%s-%d", name, time.Now().UnixNano()%1_000_000)
	commitMsg := fmt.Sprintf("templates(%s): propose via harmostes UI\n\nAuthored in the harmostes UI by %s; applies the edited\ntemplate to %s (ADR-0012 §5: git stays the source of\ntruth — the cluster receives this through Flux reconciliation).", name, id.Username, ts.Path)
	if err := forge.createBranch(ctx, branch, baseSHA); err != nil {
		s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot create branch on "+ts.Host+": "+err.Error())
		return
	}
	if len(req.PayloadFiles) > 0 {
		// One tree-commit for everything: the document splice plus the payload
		// edits ride a single commit — N contents-PUTs would open N commits on
		// the working branch and shred the review diff.
		edits := []bridgeFileEdit{{Path: ts.Path, Content: []byte(updated), Create: false}}
		for _, pf := range req.PayloadFiles {
			edits = append(edits, bridgeFileEdit{Path: pf.Path, Content: []byte(pf.Content), Create: pf.Create})
		}
		err = forge.commitFiles(ctx, edits, branch, commitMsg)
	} else {
		err = forge.commitFile(ctx, ts.Path, branch, commitMsg, []byte(updated), blobSHA)
	}
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot commit to "+branch+" on "+ts.Host+": "+err.Error())
		return
	}

	title := fmt.Sprintf("templates: update %s (via harmostes UI)", name)
	body := fmt.Sprintf(
		"**Template:** `%s`\n**Author:** %s\n**Source:** proposed from the harmostes UI (template detail page)\n\n```diff\n%s\n```",
		name, id.Username, diffBody(oldSpecYAML, newSpecYAML))
	mrURL, err := forge.openMR(ctx, branch, title, body)
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot open the merge request on "+ts.Host+": "+err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(proposeResponse{URL: mrURL, Branch: branch})
}

// diffBody renders a compact line diff for the MR body (the LCS line diff
// the revisions page uses — one diff machinery, two surfaces).
func diffBody(a, b string) string {
	var out []string
	for _, l := range lineDiff(a, b) {
		mark := " "
		switch l.Kind {
		case diffLineAdded:
			mark = "+"
		case diffLineRemoved:
			mark = "-"
		}
		out = append(out, mark+" "+l.Text)
	}
	return strings.Join(out, "\n")
}

// canonicalSpecYAML is the canonical typed-spec form both sides of the
// no-op/MR diff speak (same pipeline, so the diff shows real changes only).
func canonicalSpecYAML(spec v1alpha1.WorkflowTemplateSpec) string {
	b, err := sigsyaml.Marshal(spec)
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(b), "\n")
}

// currentValuesSpec extracts the committed spec of one template entry from
// the values file — the patch base for values mode. Refuses on drift: a
// missing key or a non-mapping entry never edits a neighbour.
func currentValuesSpec(raw, valuesKey, name string) (v1alpha1.WorkflowTemplateSpec, error) {
	var spec v1alpha1.WorkflowTemplateSpec
	var root goyaml.Node
	if err := goyaml.Unmarshal([]byte(raw), &root); err != nil {
		return spec, fmt.Errorf("source file is not valid YAML: %w", err)
	}
	if len(root.Content) == 0 {
		return spec, fmt.Errorf("source file is empty")
	}
	top := root.Content[0]
	if top.Kind != goyaml.MappingNode {
		return spec, fmt.Errorf("source file is not a mapping — cannot read templates")
	}
	ti := keyIndex(top, valuesKey)
	if ti < 0 {
		return spec, fmt.Errorf("no %q mapping in the source file", valuesKey)
	}
	templates := top.Content[ti+1]
	if templates.Kind != goyaml.MappingNode {
		return spec, fmt.Errorf("%q is not a mapping in the source file", valuesKey)
	}
	ei := keyIndex(templates, name)
	if ei < 0 {
		return spec, fmt.Errorf("template %q is not present in the source file — the source has drifted; reconcile first", name)
	}
	entry := templates.Content[ei+1]
	if entry.Kind != goyaml.MappingNode {
		return spec, fmt.Errorf("template %q is not a mapping in the source file", name)
	}
	var m map[string]any
	if err := entry.Decode(&m); err != nil {
		return spec, fmt.Errorf("template %q does not decode: %w", name, err)
	}
	b, err := sigsyaml.Marshal(m)
	if err == nil {
		err = sigsyaml.Unmarshal(b, &spec)
	}
	if err != nil {
		return spec, fmt.Errorf("template %q does not decode into a WorkflowTemplate spec: %w", name, err)
	}
	return spec, nil
}

// templateSourceOf resolves the propose target for a template (three-tier
// 1c): the CR's own spec.source when declared (the template knows its home),
// else the environment-level source (the kernel chart values — the
// pre-three-tier shape). A declared-but-invalid source refuses — a template
// pointing at an unusable repo must not silently fall back to the shared
// values file (that would put the edit in the WRONG repo, which is worse
// than no edit). The bool is true when the target is a standalone template
// document (document mode) rather than a values fragment.
func templateSourceOf(env *TemplateSource, spec *v1alpha1.TemplateSourceSpec) (*TemplateSource, bool, error) {
	if spec == nil {
		if env == nil {
			return nil, false, fmt.Errorf("no source configured")
		}
		if env.ValuesKey == "" {
			// Document-mode env (repo root): the edit surface needs the
			// per-template path only a CR's spec.source carries — a CR-less
			// legacy template has no honest target under a root-shaped env.
			return nil, false, fmt.Errorf("environment source is document-mode (no valuesKey) — editing requires the template to declare spec.source")
		}
		return env, false, nil // values mode
	}
	if err := spec.Validate(); err != nil {
		return nil, false, err
	}
	branch := spec.Branch
	if branch == "" {
		branch = "main"
	}
	slash := strings.Index(spec.Repo, "/")
	apiBase := ""
	if env != nil {
		apiBase = env.APIBase // transport override only (self-hosted hosts; the fake forge in tests)
	}
	return &TemplateSource{
		Host:       spec.Forge,
		Owner:      spec.Repo[:slash],
		Repo:       spec.Repo[slash+1:],
		BaseBranch: branch,
		Path:       spec.Path,
		APIBase:    apiBase,
	}, true, nil // document mode
}

// ── forge client surface ─────────────────────────────────────────────────────
// Four operations per host: read a branch head, read/write one file, commit
// many files at once (the multi-file proposal, #1077 slice 3c), open a merge
// request. Everything else (issues, releases, …) is out of scope by design —
// the token needs nothing more.

// bridgeFileEdit is one file landed by a multi-file commit: the template
// document splice plus any payload files. Create=false updates an existing
// blob; Create=true adds a new one (GitLab's commits API wants the action
// spelled; the git data API doesn't care).
type bridgeFileEdit struct {
	Path    string
	Content []byte
	Create  bool
}

type forgeClient interface {
	branchHead(ctx context.Context, branch string) (string, error)
	getFile(ctx context.Context, path, ref string) (blobSHA string, content []byte, err error)
	listDir(ctx context.Context, dir, ref string) ([]sourceEntry, error)
	createBranch(ctx context.Context, name, sha string) error
	getBlob(ctx context.Context, sha string) ([]byte, error)
	commitFile(ctx context.Context, path, branch, message string, content []byte, blobSHA string) error
	commitFiles(ctx context.Context, files []bridgeFileEdit, branch, message string) error
	openMR(ctx context.Context, branch, title, body string) (string, error)
}

// forgeMissing reports whether a getFile error is the file's ABSENCE (both
// clients embed the REST status in their error text) rather than a transport
// failure. The new-file uniqueness probe (#1087) leans on it: "absent" may
// proceed, a dead forge must never read as an unused name.
func forgeMissing(err error) bool {
	return err != nil && strings.Contains(err.Error(), ": 404 ")
}

func (s *Server) forgeFor(ts *TemplateSource, token string) forgeClient {
	switch ts.Host {
	case "gitlab":
		return &gitlabClient{ts: ts, token: token, hc: http.DefaultClient}
	default:
		return &githubClient{ts: ts, token: token, hc: http.DefaultClient}
	}
}

// githubClient — REST v3, raw net/http.
type githubClient struct {
	ts    *TemplateSource
	token string
	hc    *http.Client
}

func (g *githubClient) apiBase() string {
	if g.ts.APIBase != "" {
		return strings.TrimSuffix(g.ts.APIBase, "/")
	}
	return "https://api.github.com"
}

func (g *githubClient) do(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, g.apiBase()+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (g *githubClient) branchHead(ctx context.Context, branch string) (string, error) {
	var out struct {
		Object struct{ SHA string } `json:"object"`
	}
	if err := g.do(ctx, http.MethodGet, "/repos/"+g.ts.Owner+"/"+g.ts.Repo+"/git/ref/heads/"+url.PathEscape(branch), nil, &out); err != nil {
		return "", err
	}
	return out.Object.SHA, nil
}

func (g *githubClient) getFile(ctx context.Context, path, ref string) (string, []byte, error) {
	var out struct {
		SHA     string `json:"sha"`
		Content string `json:"content"`
	}
	p := "/repos/" + g.ts.Owner + "/" + g.ts.Repo + "/contents/" + path + "?ref=" + url.QueryEscape(ref)
	if err := g.do(ctx, http.MethodGet, p, nil, &out); err != nil {
		return "", nil, err
	}
	content, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	if err != nil {
		return "", nil, fmt.Errorf("decode file content: %w", err)
	}
	return out.SHA, content, nil
}

// listDir reads one directory's entries (the contents API returns a JSON
// array for dirs, an object for files — the shape discriminator).
func (g *githubClient) listDir(ctx context.Context, dir, ref string) ([]sourceEntry, error) {
	var out []sourceEntry
	p := "/repos/" + g.ts.Owner + "/" + g.ts.Repo + "/contents/" + dir + "?ref=" + url.QueryEscape(ref)
	if err := g.do(ctx, http.MethodGet, p, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (g *githubClient) createBranch(ctx context.Context, name, sha string) error {
	body := map[string]any{"ref": "refs/heads/" + name, "sha": sha}
	return g.do(ctx, http.MethodPost, "/repos/"+g.ts.Owner+"/"+g.ts.Repo+"/git/refs", body, nil)
}

func (g *githubClient) commitFile(ctx context.Context, path, branch, message string, content []byte, blobSHA string) error {
	body := map[string]any{
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
		"branch":  branch,
		"sha":     blobSHA,
	}
	return g.do(ctx, http.MethodPut, "/repos/"+g.ts.Owner+"/"+g.ts.Repo+"/contents/"+path, body, nil)
}

// getBlob reads an old blob by its SHA — the Base Revision conflict diff
// (current-vs-base) needs the file as of the SHA the editor loaded (#1113).
func (g *githubClient) getBlob(ctx context.Context, sha string) ([]byte, error) {
	var out struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := g.do(ctx, http.MethodGet, "/repos/"+g.ts.Owner+"/"+g.ts.Repo+"/git/blobs/"+url.PathEscape(sha), nil, &out); err != nil {
		return nil, err
	}
	return decodeForgeBlob(out.Content, out.Encoding)
}

// decodeForgeBlob decodes a git-blob payload: base64 by default, raw when
// the host says so.
func decodeForgeBlob(content, encoding string) ([]byte, error) {
	if encoding == "" || encoding == "base64" {
		b, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(content, "\n", ""))
		if err != nil {
			return nil, fmt.Errorf("decode blob content: %w", err)
		}
		return b, nil
	}
	return []byte(content), nil
}

// commitFiles lands every edit as ONE commit via the git data API: blob
// each file, grow the base commit's tree, commit against the branch head,
// fast-forward the ref. Never N contents-PUTs — those open N commits.
func (g *githubClient) commitFiles(ctx context.Context, files []bridgeFileEdit, branch, message string) error {
	ownerRepo := "/repos/" + g.ts.Owner + "/" + g.ts.Repo
	// The working branch was just created at the base head; resolve it to
	// anchor the new commit (parent + base_tree).
	headSHA, err := g.branchHead(ctx, branch)
	if err != nil {
		return err
	}
	var base struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := g.do(ctx, http.MethodGet, ownerRepo+"/git/commits/"+url.PathEscape(headSHA), nil, &base); err != nil {
		return err
	}
	tree := make([]map[string]string, 0, len(files))
	for _, f := range files {
		var blob struct {
			SHA string `json:"sha"`
		}
		body := map[string]string{
			"content":  base64.StdEncoding.EncodeToString(f.Content),
			"encoding": "base64",
		}
		if err := g.do(ctx, http.MethodPost, ownerRepo+"/git/blobs", body, &blob); err != nil {
			return err
		}
		tree = append(tree, map[string]string{"path": f.Path, "mode": "100644", "type": "blob", "sha": blob.SHA})
	}
	var newTree struct {
		SHA string `json:"sha"`
	}
	if err := g.do(ctx, http.MethodPost, ownerRepo+"/git/trees", map[string]any{"base_tree": base.Tree.SHA, "tree": tree}, &newTree); err != nil {
		return err
	}
	var commit struct {
		SHA string `json:"sha"`
	}
	payload := map[string]any{"message": message, "tree": newTree.SHA, "parents": []string{headSHA}}
	if err := g.do(ctx, http.MethodPost, ownerRepo+"/git/commits", payload, &commit); err != nil {
		return err
	}
	ref := map[string]any{"sha": commit.SHA, "force": false}
	return g.do(ctx, http.MethodPatch, ownerRepo+"/git/refs/heads/"+url.PathEscape(branch), ref, nil)
}

func (g *githubClient) openMR(ctx context.Context, branch, title, body string) (string, error) {
	var out struct {
		HTMLURL string `json:"html_url"`
	}
	payload := map[string]any{"title": title, "body": body, "head": branch, "base": g.ts.BaseBranch}
	if err := g.do(ctx, http.MethodPost, "/repos/"+g.ts.Owner+"/"+g.ts.Repo+"/pulls", payload, &out); err != nil {
		return "", err
	}
	return out.HTMLURL, nil
}

// gitlabClient — REST v4. GitLab is project-path based and forks MR and
// branch APIs under /projects/<url-encoded path>.
type gitlabClient struct {
	ts    *TemplateSource
	token string
	hc    *http.Client
}

func (g *gitlabClient) apiBase() string {
	if g.ts.APIBase != "" {
		return strings.TrimSuffix(g.ts.APIBase, "/")
	}
	return "https://gitlab.com/api/v4"
}

func (g *gitlabClient) project() string {
	return url.PathEscape(g.ts.Owner + "/" + g.ts.Repo)
}

func (g *gitlabClient) do(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, g.apiBase()+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("PRIVATE-TOKEN", g.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (g *gitlabClient) branchHead(ctx context.Context, branch string) (string, error) {
	var out struct {
		Commit struct{ ID string } `json:"commit"`
	}
	p := "/projects/" + g.project() + "/repository/branches/" + url.PathEscape(branch)
	if err := g.do(ctx, http.MethodGet, p, nil, &out); err != nil {
		return "", err
	}
	return out.Commit.ID, nil
}

func (g *gitlabClient) getFile(ctx context.Context, path, ref string) (string, []byte, error) {
	var out struct {
		Content string `json:"content"`
		BlobID  string `json:"blob_id"`
	}
	p := "/projects/" + g.project() + "/repository/files/" + url.PathEscape(path) + "?ref=" + url.QueryEscape(ref)
	if err := g.do(ctx, http.MethodGet, p, nil, &out); err != nil {
		return "", nil, err
	}
	content, err := base64.StdEncoding.DecodeString(out.Content)
	if err != nil {
		return "", nil, fmt.Errorf("decode file content: %w", err)
	}
	// blob_id is the GitLab twin of GitHub's blob sha — the Base Revision
	// identity (#1113). Older fixtures/mocks omit it: "" (no compare).
	return out.BlobID, content, nil
}

// getBlob reads an old blob by its sha — the Base Revision conflict diff
// needs the file as of the SHA the editor loaded (#1113).
func (g *gitlabClient) getBlob(ctx context.Context, sha string) ([]byte, error) {
	var out struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	p := "/projects/" + g.project() + "/repository/blobs/" + url.PathEscape(sha)
	if err := g.do(ctx, http.MethodGet, p, nil, &out); err != nil {
		return nil, err
	}
	return decodeForgeBlob(out.Content, out.Encoding)
}

// listDir reads one directory's entries via the repository tree API.
func (g *gitlabClient) listDir(ctx context.Context, dir, ref string) ([]sourceEntry, error) {
	var out []sourceEntry
	p := "/projects/" + g.project() + "/repository/tree?path=" + url.QueryEscape(dir) +
		"&ref=" + url.QueryEscape(ref) + "&per_page=100"
	if err := g.do(ctx, http.MethodGet, p, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (g *gitlabClient) createBranch(ctx context.Context, name, sha string) error {
	p := "/projects/" + g.project() + "/repository/branches?branch=" + url.QueryEscape(name) + "&ref=" + url.QueryEscape(sha)
	return g.do(ctx, http.MethodPost, p, nil, nil)
}

func (g *gitlabClient) commitFile(ctx context.Context, path, branch, message string, content []byte, _ string) error {
	body := map[string]any{
		"branch":         branch,
		"commit_message": message,
		"actions": []map[string]string{{
			"action":    "update",
			"file_path": path,
			"content":   string(content),
		}},
	}
	return g.do(ctx, http.MethodPost, "/projects/"+g.project()+"/repository/commits", body, nil)
}

// commitFiles lands every edit as ONE commit: the commits API takes the
// whole action list in a single POST, the action spelled per file.
func (g *gitlabClient) commitFiles(ctx context.Context, files []bridgeFileEdit, branch, message string) error {
	actions := make([]map[string]string, 0, len(files))
	for _, f := range files {
		action := "update"
		if f.Create {
			action = "create"
		}
		actions = append(actions, map[string]string{
			"action":    action,
			"file_path": f.Path,
			"content":   string(f.Content),
		})
	}
	body := map[string]any{
		"branch":         branch,
		"commit_message": message,
		"actions":        actions,
	}
	return g.do(ctx, http.MethodPost, "/projects/"+g.project()+"/repository/commits", body, nil)
}

func (g *gitlabClient) openMR(ctx context.Context, branch, title, body string) (string, error) {
	var out struct {
		WebURL string `json:"web_url"`
	}
	payload := map[string]any{
		"source_branch":        branch,
		"target_branch":        g.ts.BaseBranch,
		"title":                title,
		"description":          body,
		"remove_source_branch": true,
	}
	if err := g.do(ctx, http.MethodPost, "/projects/"+g.project()+"/merge_requests", payload, &out); err != nil {
		return "", err
	}
	return out.WebURL, nil
}
