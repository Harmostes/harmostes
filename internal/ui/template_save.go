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
// document validation → ownership class → owner isolation → resourceVersion
// optimistic concurrency (the apiserver's RV is the authority; an
// interleaved write is a 409 the editor resolves by reloading).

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
// CR resourceVersion the editor was rendered from (the Base Revision of the
// cluster-native half — CR writes ride the apiserver's own concurrency, no
// forge-base machinery needed here).
type saveRequest struct {
	Document        string `json:"document"`
	ResourceVersion string `json:"resourceVersion"`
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
		http.Error(w, "A document is required (JSON body {document: <yaml>, resourceVersion: <rv>})", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.ResourceVersion) == "" {
		recordWrite(action, "error")
		http.Error(w, "resourceVersion is required — the editor must carry the CR version it was rendered from", http.StatusBadRequest)
		return
	}

	// The document must parse through the typed shape the page renders from
	// (sigsyaml — the JSON-tag projection), with identity pinned to the URL.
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

	// Optimistic concurrency: the editor carried the resourceVersion it was
	// rendered from. A mismatch means the object moved since (another tab,
	// a cluster write, the recorder's annotation write) — the client
	// reloads and re-applies. The apiserver comparison is the authority;
	// this pre-check only saves a round-trip.
	if req.ResourceVersion != live.ResourceVersion {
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

	// Apply the edited spec; every server-owned label (owner, provenance,
	// Flux ownership) and annotation (revision history, landings) stays
	// untouched — the document is the config surface, not the bookkeeping.
	live.Spec = doc.Spec
	if err := s.k8sClient.Update(r.Context(), &live); err != nil {
		if apierrors.IsConflict(err) {
			recordWrite(action, "conflict")
			http.Error(w, fmt.Sprintf("Template %q changed since this page loaded — reload to see the current revision, then re-apply your edit", name), http.StatusConflict)
			return
		}
		recordWrite(action, "error")
		s.logger.Error("template save", "name", name, "owner", owner, "err", err)
		http.Error(w, "Failed to save template: "+err.Error(), http.StatusInternalServerError)
		return
	}

	recordWrite(action, "saved")
	s.logger.Info("template saved (cluster-native)", "name", name, "owner", owner, "resourceVersion", live.ResourceVersion)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"resourceVersion": live.ResourceVersion,
		"redirect":        "/templates/" + name,
	})
}
