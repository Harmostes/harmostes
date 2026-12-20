package ui

// Template export (editing arc #1112, ADR-0012 amendments 2026-12-16):
// Export is the SOLE UI path from a cluster-native template into the
// template repository — the explicit promotion step. A cluster-native
// template lives in the cluster (human-driven, saved as a CR); exporting
// promotes the SAVED template: the document is rendered from the live CR on
// the server, never from the browser, and lands as a new file at the
// per-template directory layout templates/<name>/template.yaml under the
// environment's template source (document mode — the layout the monorepo
// and every CR-declared source use).
//
// The 5b new-file propose machinery (#1087) survives verbatim as the
// engine: the uniqueness leg (the target file must be ABSENT — a dead
// forge must never read as an unused name, forgeMissing splits absence
// from transport failure), payload path whitelisting and prefix, the ONE
// tree-commit of creations, the branch + merge request. What changed is
// the GATE: the route is no longer a creation shortcut. It requires a
// saved cluster-native CR (404 when no CR exists, 409 for Flux-owned /
// unknown classes, owner isolation as on save) and only the environment
// source can name the target repository.
//
// POST /templates/new/propose stays registered as a loud 410: the retired
// shortcut must never fall through to /templates/{name}/propose with
// name="new".

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

// skeletonTemplateDocument renders the canonical minimal WorkflowTemplate
// document a new-file author starts from — the same typed shape
// templateYAMLOf marshals (identity + spec, no status), with realistic
// built-in plugin refs (workspace prepare, noop gate and deploy) so the
// skeleton compiles as-is (pinned by TestSkeletonTemplateDocument_ in
// source_bridge_test.go). The authoring page hands it to the client
// (templates_ui.go); the create route validates whatever comes back.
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

// exportTemplateDocument renders the SAVED template's canonical document for
// the repository: identity + spec only — no namespace, no cluster labels
// (owner/provenance are cluster bookkeeping, not repo content), no status.
func exportTemplateDocument(t *v1alpha1.WorkflowTemplate) (string, error) {
	doc := templateDocument{
		APIVersion: v1alpha1.SchemeGroupVersion.Identifier(),
		Kind:       "WorkflowTemplate",
		Metadata:   templateDocumentMeta{Name: t.Name},
		Spec:       t.Spec,
	}
	b, err := sigsyaml.Marshal(doc)
	if err != nil {
		return "", err
	}
	return string(b), nil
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

// handleTemplateNewProposeRetired answers the retired 5b creation shortcut
// loudly (410): new templates always start cluster-native (Save creates the
// CR; Export is the sole UI path into the repository). Kept as a literal
// route so a stale client cannot fall through to /templates/{name}/propose
// with name="new".
func (s *Server) handleTemplateNewProposeRetired(w http.ResponseWriter, r *http.Request) {
	http.Error(w, "The new-template propose shortcut is retired — create a cluster-native template (Save) and export it from its page (POST /templates/{name}/export)", http.StatusGone)
}

// handleTemplateExport promotes a SAVED cluster-native template into the
// environment's template repository as a branch + MR/PR carrying
// templates/<name>/template.yaml (plus any whitelisted payload files).
// POST /templates/{name}/export.
func (s *Server) handleTemplateExport(w http.ResponseWriter, r *http.Request) {
	const action = "template-export"
	id := identityFromContext(r.Context())
	if !s.mayWrite(id) {
		if id == nil {
			s.logger.Warn("template export rejected — no identity in context")
		} else {
			s.logger.Warn("template export rejected — identity provenance", "user", id.Username, "dev", id.Dev)
		}
		recordWrite(action, "forbidden")
		http.Error(w, "403 Forbidden — this identity may not take write actions", http.StatusForbidden)
		return
	}

	// Same-origin guard (CSRF): cookie-authenticated JSON write, same as the
	// save/lifecycle routes.
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host {
			s.logger.Warn("template export rejected — cross-origin", "origin", origin, "host", r.Host)
			recordWrite(action, "forbidden")
			http.Error(w, "403 Forbidden — cross-origin write", http.StatusForbidden)
			return
		}
	}

	name := r.PathValue("name")

	// Gated on a SAVED CR: the export promotes the saved template — no CR,
	// nothing to export (the retired creation shortcut used to stand in for
	// a CR here).
	var live v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(r.Context(), client.ObjectKey{Namespace: s.namespace, Name: name}, &live); err != nil {
		recordWrite(action, "error")
		if apierrors.IsNotFound(err) {
			http.Error(w, fmt.Sprintf("Template not found: %s — save the cluster-native template before exporting it", name), http.StatusNotFound)
			return
		}
		http.Error(w, "Failed to load template: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Ownership class gate: only the cluster-native class exports — a
	// repo-delivered template already lives in its repository (change it
	// there or via the propose escape hatch), and unmanaged legacy CRs have
	// no authoring class to promote.
	prov := templateProvenanceOf(&live)
	switch prov.Class {
	case provenanceClusterNative:
		// the exportable class
	case provenanceRepoDelivered:
		recordWrite(action, "forbidden")
		http.Error(w, fmt.Sprintf("Template %q is repo-delivered (owned by Flux kustomization %q) — it already lives in its template repository; change it there (or propose via MR)", name, prov.FluxOwner), http.StatusConflict)
		return
	default:
		recordWrite(action, "forbidden")
		http.Error(w, fmt.Sprintf("Template %q is not a cluster-native template — it carries no %s=%s provenance label; only UI-authored templates are exported", name, v1alpha1.ProvenanceLabel, v1alpha1.ProvenanceUI), http.StatusConflict)
		return
	}

	// Owner isolation — the detail page's rule applied to writes: a
	// cluster-native template belongs to its owner (admins keep the
	// cross-tenant exception).
	owner := s.visibleOwner(id)
	if live.Labels[v1alpha1.OwnerLabel] != owner && !s.isAdmin(id) {
		recordWrite(action, "forbidden")
		http.Error(w, "Template not found: "+name, http.StatusNotFound)
		return
	}

	// Optional payload files (the 5b payload machinery survives): the body
	// is optional — the detail page's Export button sends none — and paths
	// are refused at the door, before any forge call.
	var req struct {
		PayloadFiles []proposePayloadFile `json:"payloadFiles"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req) // empty/non-JSON body = no payload files
	}
	for _, pf := range req.PayloadFiles {
		if !payloadPathOk(pf.Path) {
			recordWrite(action, "error")
			http.Error(w, fmt.Sprintf("payload file path %q must stay under tasks/ or plugins/", pf.Path), http.StatusBadRequest)
			return
		}
	}

	// Target resolution: the environment-level template source names the
	// template repository (a cluster-native template has no declared repo
	// of its own). Unset → the absent-surface posture (501); values-mode →
	// a new template has no values entry to occupy (400 naming the
	// document-mode shape every template source has used since the
	// monorepo).
	ts := s.templateSource
	if ts == nil {
		recordWrite(action, "error")
		http.Error(w, "No template source configured — exporting needs HARMOSTES_TEMPLATE_SOURCE (host, owner, repo, path, valuesKey) naming the template repository", http.StatusNotImplemented)
		return
	}
	if ts.ValuesKey != "" {
		recordWrite(action, "error")
		http.Error(w, "Environment source is values-mode (valuesKey set) — exporting needs a document-mode source (valuesKey unset) naming the templates repo root", http.StatusBadRequest)
		return
	}
	forge := s.forgeFor(ts, s.sourceToken)

	docPath := newTemplateDocPath(ts, name)

	// Uniqueness leg: the forge target must be ABSENT — an MR that clobbers
	// an existing source file is silent corruption, and a dead forge must
	// never read as an unused name (forgeMissing splits absence from
	// transport failure).
	_, _, err := forge.getFile(r.Context(), docPath, ts.BaseBranch)
	switch {
	case err == nil:
		recordWrite(action, "error")
		http.Error(w, fmt.Sprintf("%s already exists on %s — the template is already in the repository (or a same-named file is)", docPath, ts.Host), http.StatusConflict)
		return
	case !forgeMissing(err):
		recordWrite(action, "error")
		http.Error(w, "Cannot read "+docPath+" on "+ts.Host+": "+err.Error(), http.StatusBadGateway)
		return
	}

	baseSHA, err := forge.branchHead(r.Context(), ts.BaseBranch)
	if err != nil {
		recordWrite(action, "error")
		http.Error(w, "Cannot read "+ts.Host+" source: "+err.Error(), http.StatusBadGateway)
		return
	}

	// The exported document is the SAVED template's canonical projection.
	doc, err := exportTemplateDocument(&live)
	if err != nil {
		recordWrite(action, "error")
		http.Error(w, "Failed to render the template document: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// One tree-commit for everything: the new document plus any payload
	// files, every edit a creation, payload paths under the template's own
	// directory (the drawer's layout mirrored for writes).
	edits := make([]bridgeFileEdit, 0, len(req.PayloadFiles)+1)
	edits = append(edits, bridgeFileEdit{Path: docPath, Content: []byte(doc), Create: true})
	for _, pf := range req.PayloadFiles {
		edits = append(edits, bridgeFileEdit{
			Path:    path.Join(newTemplateDir(ts, name), pf.Path),
			Content: []byte(pf.Content),
			Create:  true,
		})
	}

	branch := fmt.Sprintf("harmostes-ui/export-%s-%d", name, time.Now().UnixNano()%1_000_000)
	commitMsg := fmt.Sprintf("templates(%s): exported from harmostes UI\n\nExported in the harmostes UI by %s; promotes the cluster-native\ntemplate to %s as a new file (ADR-0012 amendments 2026-12-16:\nExport is the sole UI path into the repository; Flux adopts the\nsame-named CR once this lands).", name, id.Username, docPath)
	if err := forge.createBranch(r.Context(), branch, baseSHA); err != nil {
		recordWrite(action, "error")
		http.Error(w, "Cannot create branch on "+ts.Host+": "+err.Error(), http.StatusBadGateway)
		return
	}
	if err := forge.commitFiles(r.Context(), edits, branch, commitMsg); err != nil {
		recordWrite(action, "error")
		http.Error(w, "Cannot commit to "+branch+" on "+ts.Host+": "+err.Error(), http.StatusBadGateway)
		return
	}

	title := fmt.Sprintf("templates: add %s (exported from harmostes UI)", name)
	body := fmt.Sprintf(
		"**Template:** `%s`\n**Author:** %s\n**Source:** exported from a cluster-native template in the harmostes UI\n\n```diff\n%s\n```",
		name, id.Username, diffBody("", doc))
	mrURL, err := forge.openMR(r.Context(), branch, title, body)
	if err != nil {
		recordWrite(action, "error")
		http.Error(w, "Cannot open the merge request on "+ts.Host+": "+err.Error(), http.StatusBadGateway)
		return
	}

	recordWrite(action, "created")
	s.logger.Info("template exported (cluster-native → repo)", "name", name, "owner", owner, "branch", branch)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(proposeResponse{URL: mrURL, Branch: branch})
}
