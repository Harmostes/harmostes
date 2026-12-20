package ui

// Revision revert (editing arc #1114, ADR-0012 amendments 2026-12-16): a
// saved cluster-native template's state undoes by writing a PRIOR recorded
// revision's spec back as the new head — a plain CR write. The template
// history recorder appends the new revision on its next reconcile; the
// recorded history is never rewritten (the old entries stay exactly as
// recorded — the revert is a forward move whose spec equals the chosen past
// one). No new store: the ?rev=N switcher's annotation-carried history is
// the record.
//
// Guard chain mirrors the save route: mayWrite → same-origin → valid rev →
// load CR → ownership class (cluster-native only — a repo-delivered
// template's history is owned by its repository, unknown CRs have no revert
// surface) → owner isolation → rev range + head no-op → RV-guarded Update
// with re-read/retry against the fresh revision list.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

// revertRequest is the detail page's revert body: the revision to write back.
type revertRequest struct {
	Rev int `json:"rev"`
}

// handleTemplateRevert reverts a cluster-native template to a recorded
// revision. POST /templates/{name}/revert.
func (s *Server) handleTemplateRevert(w http.ResponseWriter, r *http.Request) {
	const action = "template-revert"
	id := identityFromContext(r.Context())
	if !s.mayWrite(id) {
		if id == nil {
			s.logger.Warn("template revert rejected — no identity in context")
		} else {
			s.logger.Warn("template revert rejected — identity provenance", "user", id.Username, "dev", id.Dev)
		}
		recordWrite(action, "forbidden")
		http.Error(w, "403 Forbidden — this identity may not take write actions", http.StatusForbidden)
		return
	}

	// Same-origin guard (CSRF): cookie-authenticated JSON write, same as the
	// save/lifecycle/create routes.
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host {
			s.logger.Warn("template revert rejected — cross-origin", "origin", origin, "host", r.Host)
			recordWrite(action, "forbidden")
			http.Error(w, "403 Forbidden — cross-origin write", http.StatusForbidden)
			return
		}
	}

	name := r.PathValue("name")
	var req revertRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Rev < 1 {
		recordWrite(action, "error")
		http.Error(w, "A revision is required (JSON body {rev: <n>}) — the revision number to revert to", http.StatusBadRequest)
		return
	}

	// Load the live CR: the revert is an UPDATE of the existing object.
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

	// Ownership class gate: only the cluster-native class reverts in-cluster.
	// Repo-delivered history belongs to the repository (a revert there is a
	// git revert / new MR); unmanaged legacy CRs have no authoring class.
	prov := templateProvenanceOf(&live)
	switch prov.Class {
	case provenanceClusterNative:
		// the revertable class
	case provenanceRepoDelivered:
		recordWrite(action, "forbidden")
		http.Error(w, fmt.Sprintf("Template %q is repo-delivered (owned by Flux kustomization %q) — its history lives in its template repository; revert it there", name, prov.FluxOwner), http.StatusConflict)
		return
	default:
		recordWrite(action, "forbidden")
		http.Error(w, fmt.Sprintf("Template %q is not a cluster-native template — it carries no %s=%s provenance label; only UI-authored templates are reverted here", name, v1alpha1.ProvenanceLabel, v1alpha1.ProvenanceUI), http.StatusConflict)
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

	// The write: spec = the chosen revision's spec. RV-guarded by the
	// apiserver; an interleaved write (e.g. the history recorder's
	// annotation append) re-reads and retries against the fresh history.
	const maxAttempts = 3
	cur := live
	for attempt := 1; ; attempt++ {
		revs := templateRevisions(&cur)
		if req.Rev > len(revs) {
			recordWrite(action, "error")
			http.Error(w, fmt.Sprintf("Unknown revision: r%d (the template has %d revision(s))", req.Rev, len(revs)), http.StatusNotFound)
			return
		}
		target := revs[req.Rev-1].Spec
		if reflect.DeepEqual(target, cur.Spec) {
			recordWrite(action, "error")
			http.Error(w, fmt.Sprintf("Revision r%d is already the head — nothing to revert", req.Rev), http.StatusBadRequest)
			return
		}
		cur.Spec = target
		err := s.k8sClient.Update(r.Context(), &cur)
		if err == nil {
			break
		}
		if !apierrors.IsConflict(err) {
			recordWrite(action, "error")
			s.logger.Error("template revert", "name", name, "owner", owner, "err", err)
			http.Error(w, "Failed to revert template: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if attempt >= maxAttempts {
			recordWrite(action, "conflict")
			http.Error(w, fmt.Sprintf("Template %q changed while reverting — reload the page and retry", name), http.StatusConflict)
			return
		}
		var fresh v1alpha1.WorkflowTemplate
		if gerr := s.k8sClient.Get(r.Context(), client.ObjectKey{Namespace: s.namespace, Name: name}, &fresh); gerr != nil {
			recordWrite(action, "error")
			http.Error(w, "Failed to reload template: "+gerr.Error(), http.StatusInternalServerError)
			return
		}
		cur = fresh
	}

	recordWrite(action, "reverted")
	s.logger.Info("template reverted (cluster-native)", "name", name, "owner", owner, "rev", req.Rev)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"redirect": "/templates/" + name,
	})
}
