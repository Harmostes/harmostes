package ui

// New-file template authoring (canvas slice 5b, #1087): the propose bridge
// only edits templates that EXIST — a live CR resolves the target (three-tier
// 1c) and the committed file anchors the splice. A NEW template has neither:
// the environment-level source is the only target, the document lands as a
// fresh file at the source's templates/<name>/template.yaml layout (the same
// per-template directory the CR-declared sources point at), and uniqueness
// is checked against BOTH the live cluster and the forge before a single
// byte is written. Delivery is unchanged (ADR-0012 §5): the MR/PR is the
// artifact; Flux reconciliation brings the template into the cluster.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	sigsyaml "sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/graph"
)

// skeletonTemplateDocument renders the canonical minimal WorkflowTemplate
// document a new-file author starts from — the same typed shape
// templateYAMLOf marshals (identity + spec, no status), with realistic
// built-in plugin refs (workspace prepare, noop gate and deploy) so the
// skeleton compiles as-is (pinned by TestSkeletonTemplateDocument_ in
// source_bridge_test.go). The authoring page hands it to the client
// (templates_ui.go); the propose-new route validates whatever comes back.
func (s *Server) skeletonTemplateDocument(name string) string {
	doc := templateDocument{
		APIVersion: v1alpha1.SchemeGroupVersion.Identifier(),
		Kind:       "WorkflowTemplate",
		Metadata:   templateDocumentMeta{Name: name},
		Spec: v1alpha1.WorkflowTemplateSpec{
			Description: "TODO: what does this template do? Instances compose from it (the creation form renders this text).",
			Prepare:     v1alpha1.PrepareSpec{Plugin: v1alpha1.PluginRef{Name: "workspace"}},
			Agent:       v1alpha1.AgentSpec{Gate: v1alpha1.GateRef{Plugin: v1alpha1.PluginRef{Name: "noop"}}},
			Deploy:      v1alpha1.DeploySpec{Plugin: v1alpha1.PluginRef{Name: "noop"}},
		},
	}
	b, err := sigsyaml.Marshal(doc)
	if err != nil {
		return "# template serialization failed: " + err.Error()
	}
	return string(b)
}

// newTemplateDir is the repo-relative directory a NEW template's files live
// under: one directory per template, joined under the configured source's
// path root — the layout the CR-declared sources use
// (templates/<name>/template.yaml) and the payload drawer reads beside the
// document.
func newTemplateDir(ts *TemplateSource, name string) string {
	return path.Join(ts.Path, "templates", name)
}

// newTemplateDocPath is the file the new template's document lands at.
func newTemplateDocPath(ts *TemplateSource, name string) string {
	return path.Join(newTemplateDir(ts, name), "template.yaml")
}

// handleTemplateNewPropose POSTs a NEW template document to the
// environment's template source as a branch + MR/PR. Guard order mirrors
// the propose bridge: identity gate, payload whitelist, then document
// validation, then target resolution and the two uniqueness legs — nothing
// touches the forge before every local refusal has had its chance.
func (s *Server) handleTemplateNewPropose(w http.ResponseWriter, r *http.Request) {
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
	// forge call (the write half of the drawer's read whitelist; new files
	// get no existing-layout exemption).
	for _, pf := range req.PayloadFiles {
		if !payloadPathOk(pf.Path) {
			s.renderErrorStatus(w, r, http.StatusBadRequest,
				fmt.Sprintf("payload file path %q must stay under tasks/ or plugins/", pf.Path))
			return
		}
	}

	// The document must be the real thing: parse through the same typed
	// shape the propose bridge uses, and it must NAME itself — there is no
	// page to take the name from; the file path, the payload directories
	// and the branch all derive from metadata.name.
	var doc templateDocument
	if err := sigsyaml.Unmarshal([]byte(req.Document), &doc); err != nil {
		s.renderErrorStatus(w, r, http.StatusBadRequest, "Document is not valid YAML: "+err.Error())
		return
	}
	if doc.Kind != "WorkflowTemplate" || doc.APIVersion != v1alpha1.SchemeGroupVersion.Identifier() {
		s.renderErrorStatus(w, r, http.StatusBadRequest, "Document must be a WorkflowTemplate ("+v1alpha1.SchemeGroupVersion.Identifier()+")")
		return
	}
	name := doc.Metadata.Name
	if name == "" {
		s.renderErrorStatus(w, r, http.StatusBadRequest, "Document must name itself (metadata.name) — a new template has no page to take the name from")
		return
	}
	if !workflowNameRe.MatchString(name) || len(name) > maxWorkflowNameLen {
		s.renderErrorStatus(w, r, http.StatusBadRequest, "Invalid template name: must be lowercase, alphanumeric with hyphens, max 63 characters")
		return
	}
	// The spec must compile: an MR that would never reconcile helps nobody.
	// One compiler, one defaults policy — the same graph.CompileTemplate
	// the projections, the propose bridge and the controller speak.
	graph.CompileTemplate(&v1alpha1.WorkflowTemplate{Spec: doc.Spec})

	// Target resolution: a NEW template has no CR to declare spec.source,
	// so the environment-level source is the only honest target. Unset →
	// the absent-source posture (501: the surface does not exist on this
	// deployment — not a client error).
	ts := s.templateSource
	if ts == nil {
		s.renderErrorStatus(w, r, http.StatusNotImplemented,
			"No template source configured — a new template needs HARMOSTES_TEMPLATE_SOURCE (host, owner, repo, path, valuesKey) naming the repo it lands in")
		return
	}
	if ts.ValuesKey != "" {
		// Values-mode env (splice into a values file): a NEW template has no
		// values entry to occupy — authoring needs a document-mode source
		// (valuesKey unset), which is what every template's spec.source has
		// declared since the monorepo.
		s.renderErrorStatus(w, r, http.StatusBadRequest,
			"Environment source is values-mode (valuesKey set) — new-file authoring needs a document-mode source (valuesKey unset) naming the templates repo root")
		return
	}
	forge := s.forgeFor(ts, s.sourceToken)

	// Uniqueness leg (a): the live cluster. A name the namespace already
	// carries would collide with the CR this MR eventually lands as.
	live, err := s.listTemplates(r)
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusInternalServerError, "Failed to list templates: "+err.Error())
		return
	}
	for _, t := range live {
		if t.Name == name {
			s.renderErrorStatus(w, r, http.StatusConflict,
				fmt.Sprintf("Template %q already exists in %s — propose edits on its page instead", name, s.namespace))
			return
		}
	}

	docPath := newTemplateDocPath(ts, name)

	// Uniqueness leg (b): the forge. The target file must be ABSENT — an MR
	// that clobbers an existing source file is silent corruption, and a
	// dead forge must never read as an unused name (forgeMissing splits
	// absence from transport failure).
	_, _, err = forge.getFile(r.Context(), docPath, ts.BaseBranch)
	switch {
	case err == nil:
		s.renderErrorStatus(w, r, http.StatusConflict,
			fmt.Sprintf("%s already exists on %s — a new template needs an unused name", docPath, ts.Host))
		return
	case !forgeMissing(err):
		s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot read "+docPath+" on "+ts.Host+": "+err.Error())
		return
	}

	baseSHA, err := forge.branchHead(r.Context(), ts.BaseBranch)
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot read "+ts.Host+" source: "+err.Error())
		return
	}

	// One tree-commit for everything: the new document plus any payload
	// files, every edit a creation, payload paths under the template's own
	// directory (the drawer's layout mirrored for writes).
	edits := make([]bridgeFileEdit, 0, len(req.PayloadFiles)+1)
	edits = append(edits, bridgeFileEdit{Path: docPath, Content: []byte(req.Document), Create: true})
	for _, pf := range req.PayloadFiles {
		edits = append(edits, bridgeFileEdit{
			Path:    path.Join(newTemplateDir(ts, name), pf.Path),
			Content: []byte(pf.Content),
			Create:  true,
		})
	}

	branch := fmt.Sprintf("harmostes-ui/new-%s-%d", name, time.Now().UnixNano()%1_000_000)
	commitMsg := fmt.Sprintf("templates(%s): new template via harmostes UI\n\nAuthored in the harmostes UI by %s; lands as %s\n(ADR-0012 §5: git stays the source of truth — the cluster receives\nthis through Flux reconciliation).", name, id.Username, docPath)
	if err := forge.createBranch(r.Context(), branch, baseSHA); err != nil {
		s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot create branch on "+ts.Host+": "+err.Error())
		return
	}
	if err := forge.commitFiles(r.Context(), edits, branch, commitMsg); err != nil {
		s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot commit to "+branch+" on "+ts.Host+": "+err.Error())
		return
	}

	title := fmt.Sprintf("templates: add %s (via harmostes UI)", name)
	body := fmt.Sprintf(
		"**Template:** `%s`\n**Author:** %s\n**Source:** authored in the harmostes UI (new-file authoring)\n\n```diff\n%s\n```",
		name, id.Username, diffBody("", req.Document))
	mrURL, err := forge.openMR(r.Context(), branch, title, body)
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot open the merge request on "+ts.Host+": "+err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(proposeResponse{URL: mrURL, Branch: branch})
}
