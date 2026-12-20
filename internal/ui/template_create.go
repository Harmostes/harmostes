package ui

// Cluster-native template creation (editing arc #1112, ADR-0012 amendments
// 2026-12-16): new-file authoring ALWAYS lands a cluster-native
// WorkflowTemplate CR first — Save = CR write, functional the moment it
// lands, revisioned from the first save by the template history recorder.
// The test loop runs against the saved template immediately; Export to the
// template repository is the explicit promotion step (POST
// /templates/{name}/export), never a creation shortcut.
//
// Guard chain mirrors the lifecycle routes (and the #413 workflow create):
// mayWrite → same-origin → document parse/compile → name validation →
// owner + provenance stamping → create. The document is the CONFIG surface:
// metadata from the posted YAML (labels included) is never copied onto the
// CR — ownership and provenance are server-owned labels by construction.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sigsyaml "sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/graph"
)

// createTemplateRequest is the new-template page's save body: the document
// the author built in the code island (the same canonical projection the
// save route writes).
type createTemplateRequest struct {
	Document string `json:"document"`
}

// handleTemplateCreate creates a cluster-native WorkflowTemplate CR from
// the authored document. POST /templates/new (the authoring page's Save).
func (s *Server) handleTemplateCreate(w http.ResponseWriter, r *http.Request) {
	const action = "template-create"
	id := identityFromContext(r.Context())
	if !s.mayWrite(id) {
		if id == nil {
			s.logger.Warn("template create rejected — no identity in context")
		} else {
			s.logger.Warn("template create rejected — identity provenance", "user", id.Username, "dev", id.Dev)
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
			s.logger.Warn("template create rejected — cross-origin", "origin", origin, "host", r.Host)
			recordWrite(action, "forbidden")
			http.Error(w, "403 Forbidden — cross-origin write", http.StatusForbidden)
			return
		}
	}

	var req createTemplateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Document) == "" {
		recordWrite(action, "error")
		http.Error(w, "A document is required (JSON body {document: <yaml>})", http.StatusBadRequest)
		return
	}

	// The document must parse through the typed shape the page renders
	// from (sigsyaml — the JSON-tag projection), and it must NAME itself — a
	// new template has no page/URL to take the name from.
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
	name := doc.Metadata.Name
	if name == "" {
		recordWrite(action, "error")
		http.Error(w, "Document must name itself (metadata.name) — a new template has no page to take the name from", http.StatusBadRequest)
		return
	}
	if !workflowNameRe.MatchString(name) || len(name) > maxWorkflowNameLen {
		recordWrite(action, "error")
		http.Error(w, "Invalid template name: must be lowercase, alphanumeric with hyphens, max 63 characters", http.StatusBadRequest)
		return
	}

	// Compile sanity (mirrors the save/propose paths — the one compiler,
	// the same defaults policy).
	graph.CompileTemplate(&v1alpha1.WorkflowTemplate{Spec: doc.Spec})

	// Owner stamp: the same rule as the workflow create route — a dev
	// identity is structurally unable to occupy a real user's owner label
	// (DevOwnerPrefix). The provenance label marks the human-driven class
	// (templateProvenanceOf derives it; Flux ownership wins if the template
	// is ever exported and adopted).
	owner := id.Username
	if id.Dev {
		owner = DevOwnerPrefix + owner
	}
	tmpl := &v1alpha1.WorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: s.namespace,
		},
		Spec: doc.Spec,
	}
	if err := v1alpha1.StampOwnerLabel(tmpl, owner); err != nil {
		recordWrite(action, "error")
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	tmpl.Labels[v1alpha1.ProvenanceLabel] = v1alpha1.ProvenanceUI

	if err := s.k8sClient.Create(r.Context(), tmpl); err != nil {
		if apierrors.IsAlreadyExists(err) {
			recordWrite(action, "error")
			http.Error(w, fmt.Sprintf("A template named %q already exists — open its page to edit it", name), http.StatusConflict)
			return
		}
		recordWrite(action, "error")
		s.logger.Error("create template", "name", name, "owner", owner, "err", err)
		http.Error(w, "Failed to create template: "+err.Error(), http.StatusInternalServerError)
		return
	}

	recordWrite(action, "created")
	s.logger.Info("template created (cluster-native)", "name", name, "owner", owner)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"name":     name,
		"redirect": "/templates/" + name,
	})
}
