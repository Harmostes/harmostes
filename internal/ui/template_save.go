package ui

// Cluster-native template Save (ADR-0012 amendments 2026-12-16, the
// editing-arc grill): the human-driven class saves as a CR write — instant,
// functional the moment it lands, revisioned automatically by the template
// history recorder (it appends a revision on ANY spec change; landing SHA
// optional, no new store). Repo-delivered templates are Flux-owned and
// refused here loudly (the next reconcile would revert an in-cluster edit —
// the !334 two-writer class); their human path is the MR-bridge propose
// escape hatch, and their expected author is an agent working the repo.
//
// Guard chain mirrors the lifecycle routes: mayWrite → same-origin →
// document validation → ownership class → owner isolation → base-spec
// conflict check (409) → semantic no-op → apiserver-versioned update.
//
// Concurrency: the conflict predicate is the SPEC the editor was rendered
// from (the cluster-native Base Revision — the page sends its original
// document as baseDocument), NOT the object resourceVersion. The template
// history recorder writes annotation-only updates on every spec change,
// bumping resourceVersion without touching the template — an RV comparison
// would spuriously 409 the edit right after a save. The Update itself is
// still guarded by the apiserver's resourceVersion (freshly read), and a
// conflict in the read→write window is retried against the same base check.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/graph"
)

// saveRequest is the detail page's save body: the edited document and the
// document the editor was rendered from (its Base Revision — the conflict
// predicate).
type saveRequest struct {
	Document     string `json:"document"`
	BaseDocument string `json:"baseDocument"`
}

// handleTemplateSave updates a cluster-native WorkflowTemplate CR from the
// edited document. POST /templates/{name}/save.
func (s *Server) handleTemplateSave(w http.ResponseWriter, r *http.Request) {
	const action = "template-save"
	id := identityFromContext(r.Context())
	if !s.mayWrite(id) {
		if id == nil {
			s.logger.Warn("template save rejected — no identity in context")
		} else {
			s.logger.Warn("template save rejected — identity provenance", "user", id.Username, "dev", id.Dev)
		}
		recordWrite(action, "forbidden")
		http.Error(w, "403 Forbidden — this identity may not take write actions", http.StatusForbidden)
		return
	}

	// Same-origin guard (CSRF): cookie-authenticated JSON write, same as the
	// lifecycle/create routes.
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host {
			s.logger.Warn("template save rejected — cross-origin", "origin", origin, "host", r.Host)
			recordWrite(action, "forbidden")
			http.Error(w, "403 Forbidden — cross-origin write", http.StatusForbidden)
			return
		}
	}

	name := r.PathValue("name")
	var req saveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Document) == "" {
		recordWrite(action, "error")
		http.Error(w, "A document is required (JSON body {document: <yaml>, baseDocument: <yaml>})", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.BaseDocument) == "" {
		recordWrite(action, "error")
		http.Error(w, "baseDocument is required — the editor must send the document it was rendered from (the conflict predicate)", http.StatusBadRequest)
		return
	}

	// The edited document must parse through the typed shape the page
	// renders from (sigsyaml — the JSON-tag projection), with identity
	// pinned to the URL.
	var doc templateDocument
	if err := sigsyaml.Unmarshal([]byte(req.Document), &doc); err != nil {
		recordWrite(action, "error")
		http.Error(w, "Document is not valid YAML: "+err.Error(), http.StatusBadRequest)
		return
	}
	if doc.Kind != "WorkflowTemplate" || doc.APIVersion != v1alpha1.SchemeGroupVersion.Identifier() {
		recordWrite(action, "error")
		http.Error(w, "Document must be a WorkflowTemplate ("+v1alpha1.SchemeGroupVersion.Identifier()+")", http.StatusBadRequest)
		return
	}
	if doc.Metadata.Name != name {
		recordWrite(action, "error")
		http.Error(w, fmt.Sprintf("Document names %q but this is %q's page — templates are saved one page at a time", doc.Metadata.Name, name), http.StatusBadRequest)
		return
	}

	// The base document is the page's own rendered copy — parse it through
	// the same typed shape and pin it to the same template (a base naming
	// another template would defeat the conflict predicate). The page
	// renders the LIVE CR (apiserver defaults included), so the spec
	// comparison below is exact.
	var base templateDocument
	if err := sigsyaml.Unmarshal([]byte(req.BaseDocument), &base); err != nil || base.Kind != "WorkflowTemplate" || base.Metadata.Name != name {
		recordWrite(action, "error")
		http.Error(w, "baseDocument is not this template's document — reload the page and retry", http.StatusBadRequest)
		return
	}

	// Compile sanity (mirrors the propose path — the one compiler, the same
	// defaults policy). CompileTemplate projects the fixed shape and always
	// yields nodes; the call is the parity gate, not a validator.
	graph.CompileTemplate(&v1alpha1.WorkflowTemplate{Spec: doc.Spec})

	// Load the live CR: the save is an UPDATE of the existing object — a
	// missing template is a 404 (this route never creates).
	var live v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(r.Context(), client.ObjectKey{Namespace: s.namespace, Name: name}, &live); err != nil {
		recordWrite(action, "error")
		if apierrors.IsNotFound(err) {
			http.Error(w, "Template not found: "+name, http.StatusNotFound)
			return
		}
		http.Error(w, "Failed to load template: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Ownership class gate. Repo-delivered = Flux-owned: an in-cluster edit
	// would be reverted by the next reconcile, so refuse loudly naming the
	// owner (humans change these through the repo / the propose escape
	// hatch). Unknown = unmanaged legacy CRs: no in-cluster save either.
	prov := templateProvenanceOf(&live)
	switch prov.Class {
	case provenanceClusterNative:
		// the saveable class
	case provenanceRepoDelivered:
		recordWrite(action, "forbidden")
		http.Error(w, fmt.Sprintf("Template %q is repo-delivered (owned by Flux kustomization %q) — in-cluster edits would be reverted by the next reconcile; change it in its template repository (or propose via MR)", name, prov.FluxOwner), http.StatusConflict)
		return
	default:
		recordWrite(action, "forbidden")
		http.Error(w, fmt.Sprintf("Template %q is not a cluster-native template — it carries no %s=%s provenance label; only UI-authored templates are saved here", name, v1alpha1.ProvenanceLabel, v1alpha1.ProvenanceUI), http.StatusConflict)
		return
	}

	// Owner isolation — the detail page's rule applied to writes: the
	// viewer sees repo-delivered templates, but a cluster-native template
	// belongs to its owner (admins keep the cross-tenant exception).
	owner := s.visibleOwner(id)
	if live.Labels[v1alpha1.OwnerLabel] != owner && !s.isAdmin(id) {
		recordWrite(action, "forbidden")
		http.Error(w, "Template not found: "+name, http.StatusNotFound)
		return
	}

	// Base-spec conflict gate: has the template's spec moved since the
	// editor was rendered? A changed spec (another tab, a cluster write) is
	// the conflict the user resolves by reloading. Annotation-only recorder
	// writes do not trip this — they are not spec changes.
	if !reflect.DeepEqual(live.Spec, base.Spec) {
		recordWrite(action, "conflict")
		http.Error(w, fmt.Sprintf("Template %q changed since this page loaded — reload to see the current revision, then re-apply your edit", name), http.StatusConflict)
		return
	}

	// Semantic no-op: nothing to save (a save that changes nothing would
	// still write the object and bump its RV for no reason).
	if reflect.DeepEqual(live.Spec, doc.Spec) {
		recordWrite(action, "error")
		http.Error(w, "The document is identical to the saved template — nothing to save", http.StatusBadRequest)
		return
	}

	// Update — every server-owned label (owner, provenance, Flux ownership)
	// and annotation (revision history, landings) stays untouched: the
	// document is the config surface, not the bookkeeping. The Update is
	// RV-guarded by the apiserver; a conflict in the read→write window (an
	// interleaved write, e.g. the recorder's annotation append) re-reads
	// and retries against the same base predicate.
	const maxAttempts = 3
	for attempt := 1; ; attempt++ {
		live.Spec = doc.Spec
		err := s.k8sClient.Update(r.Context(), &live)
		if err == nil {
			break
		}
		if !apierrors.IsConflict(err) {
			recordWrite(action, "error")
			s.logger.Error("template save", "name", name, "owner", owner, "err", err)
			http.Error(w, "Failed to save template: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if attempt >= maxAttempts {
			recordWrite(action, "conflict")
			http.Error(w, fmt.Sprintf("Template %q changed since this page loaded — reload to see the current revision, then re-apply your edit", name), http.StatusConflict)
			return
		}
		// Re-read and re-check the base predicate before retrying: a spec
		// change is a real conflict, not something a retry may overwrite.
		var fresh v1alpha1.WorkflowTemplate
		if gerr := s.k8sClient.Get(r.Context(), client.ObjectKey{Namespace: s.namespace, Name: name}, &fresh); gerr != nil {
			recordWrite(action, "error")
			http.Error(w, "Failed to reload template: "+gerr.Error(), http.StatusInternalServerError)
			return
		}
		if !reflect.DeepEqual(fresh.Spec, base.Spec) {
			recordWrite(action, "conflict")
			http.Error(w, fmt.Sprintf("Template %q changed since this page loaded — reload to see the current revision, then re-apply your edit", name), http.StatusConflict)
			return
		}
		live = fresh
	}

	recordWrite(action, "saved")
	s.logger.Info("template saved (cluster-native)", "name", name, "owner", owner, "resourceVersion", live.ResourceVersion)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"resourceVersion": live.ResourceVersion,
		"redirect":        "/templates/" + name,
	})
}
