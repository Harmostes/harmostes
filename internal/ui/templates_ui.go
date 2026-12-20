package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

// templateCardView is the display model for a template in the list page.
// It includes a compact pipeline graph so the template's structure is visible
// at a glance, not just as raw text.
type templateCardView struct {
	Name        string
	Description string
	Pipeline    PipelineView
	Tools       []string
	GateName    string
	Skill       string
	MaxFixes    int
	// Provenance is the derived authoring class (ADR-0012 2026-12-16):
	// cluster-native (ui-authored) vs repo-delivered (agentic-driven).
	Provenance templateProvenance
	// #538: active instances composed from THIS template (by resolved
	// templateRef) — the library's Workflows column.
	WorkflowCount int
}

// templateDetailView is the display model for the template detail page.
type templateDetailView struct {
	Name        string
	Description string
	Pipeline    PipelineView
	// Feature breakdown
	PreparePlugin string
	GateName      string
	DeployPlugin  string
	AgentModel    string
	AgentSkill    string
	AgentTools    []string
	AgentMaxFixes int
	AgentTimeout  int
	AgentScope    string
	// Usage
	WorkflowCount int
	Workflows     []string
	// Workflow Code island (ADR-0012 §2, #416): the template document as
	// YAML — the same artifact a future edit produces and reviews.
	YAML      string
	ModelPath string
	// Topology (ADR-0012 §3, #417): the compiled graph as the layered SVG
	// projection — the same geometry the run graph paints. Its NodeLinks
	// (when non-nil) make each node navigate to its inspector panel (#419).
	Topology      topologyView
	RevisionCount int // history entries incl. the live head; >1 links the revisions view

	// Version switcher + inspector (#419, ADR-0012 §7): the selected
	// revision drives EVERY projection on the page — pipeline, topology,
	// document, inspector values — consistently.
	Rev         int         // selected revision number (0 = head)
	RevOptions  []revOption // switcher entries; rendered when >1
	InspectNode string      // which node's panel is shown: template|prepare|agent|deploy
	Inspect     []inspectFieldView
	Historical  bool           // viewing a non-head revision (inspector disabled)
	Propose     *sourceSummary // configured git source (#420); nil = propose surface absent
	HasSource   bool           // the CR itself declares spec.source (#1077 slice 3b: the payload drawer's gate — the env transport source keeps Propose non-nil, but no CR source means no repo to draw from)
	MayWrite    bool           // gates the propose panel (the inspector fields gate themselves)

	// Provenance (ADR-0012 amendments 2026-12-16, the editing-arc grill):
	// the derived authoring class — cluster-native (human-driven, saved as
	// a CR write) vs repo-delivered (agentic-driven, Flux-owned; the
	// propose bridge is the human escape hatch).
	Provenance    templateProvenance
	Saveable      bool // mayWrite && cluster-native && head revision (the base document rides the page itself)
	Editable      bool // the code island mounts editable (same gate as Saveable)
	RepoDelivered bool // the propose panel's class gate (escape hatch stays on repo-delivered)
	// Revertable is the revision-revert gate (#1114): writing a recorded
	// revision's spec back as the new head is a cluster-native CR write —
	// only on a historical revision view (there is nothing to revert to at
	// the head) and only for the cluster-native class.
	Revertable bool
	// Authorable gates the document undo/redo stack (#1114): any
	// non-historical page a writer can edit — the inspector mutates the
	// document and Save (cluster-native) or Propose (repo-delivered)
	// persists it. Historical and read-only views have nothing to undo.
	Authorable bool
	// ExportLabel names the environment's template source when Export can
	// work for this template (cluster-native + document-mode env source);
	// non-empty = the export panel renders. Empty = the export surface is
	// absent (no source configured or values-mode — a new file has no
	// values entry to occupy), not a broken button (#1112).
	ExportLabel string
}

// revOption is one entry of the version switcher.
type revOption struct {
	Rev         int // 0 = head
	Label       string
	Description string
	Selected    bool
}

// inspectFieldView is an editable field rendered with its current value.
type inspectFieldView struct {
	Path     string
	Label    string
	Kind     string // string|bool|int — the input type
	Value    string // rendered value ("" = unset)
	Disabled bool   // historical revisions render read-only
}

// templateDocument is the canonical YAML projection of a WorkflowTemplate:
// identity + spec, no status, no server bookkeeping (managedFields,
// creationTimestamp). This is the document form — what an edit writes and
// what a review diffs; live runtime state belongs to the attempt views.
type templateDocument struct {
	APIVersion string                        `json:"apiVersion"`
	Kind       string                        `json:"kind"`
	Metadata   templateDocumentMeta          `json:"metadata"`
	Spec       v1alpha1.WorkflowTemplateSpec `json:"spec"`
}

type templateDocumentMeta struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// listTemplates returns all WorkflowTemplate CRs in the namespace.
func (s *Server) listTemplates(r *http.Request) ([]v1alpha1.WorkflowTemplate, error) {
	var list v1alpha1.WorkflowTemplateList
	if err := s.k8sClient.List(r.Context(), &list, client.InNamespace(s.namespace)); err != nil {
		return nil, fmt.Errorf("list workflow templates: %w", err)
	}
	return list.Items, nil
}

// handleTemplateList renders all WorkflowTemplate CRs with their pipeline graphs.
func (s *Server) handleTemplateList(w http.ResponseWriter, r *http.Request) {
	templates, err := s.listTemplates(r)
	if err != nil {
		s.renderError(w, r, "Failed to list templates: "+err.Error())
		return
	}

	// Count workflows per template (by gate plugin name, since templateRef
	// is optional — most workflows inherit structure by gate convention).
	// #538: instance counts key on the TEMPLATE the workflow composes from
	// (spec.templateRef, resolved for thin instances) — the gate-name keying
	// answered "which gate plugin" when the table asks "how many workflows".
	wfCounts := map[string]int{}
	if wfs, err := s.listAllWorkflows(r); err == nil {
		for i := range wfs {
			ref := wfs[i].Spec.TemplateRef
			if ref == "" {
				ref = "custom"
			}
			wfCounts[ref]++
		}
	}

	cards := make([]templateCardView, 0, len(templates))
	for _, t := range templates {
		gateName := t.Spec.Agent.Gate.Plugin.Name
		if gateName == "" {
			gateName = "noop"
		}
		cards = append(cards, templateCardView{
			Name:          t.Name,
			Description:   t.Spec.Description,
			Pipeline:      buildTemplatePipelineView(&t),
			Tools:         t.Spec.Agent.Tools,
			GateName:      gateName,
			Skill:         t.Spec.Agent.Skill,
			MaxFixes:      t.Spec.Agent.MaxFixes,
			Provenance:    templateProvenanceOf(&t),
			WorkflowCount: wfCounts[t.Name],
		})
	}

	s.render(w, r, "pages/templates.html", map[string]any{
		"Templates": cards,
		"MayWrite":  s.mayWrite(identityFromContext(r.Context())),
	})
}

// handleTemplateDetail renders a single WorkflowTemplate with its full pipeline
// graph, feature breakdown, and usage information.
func (s *Server) handleTemplateDetail(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		s.renderError(w, r, "template name required")
		return
	}

	tmpl := &v1alpha1.WorkflowTemplate{}
	if err := s.k8sClient.Get(r.Context(), client.ObjectKey{Namespace: s.namespace, Name: name}, tmpl); err != nil {
		s.renderError(w, r, "Failed to get template: "+err.Error())
		return
	}

	// Version switcher (#419, Conductor pattern): ?rev=N renders every
	// projection — pipeline, topology, document, inspector — from THAT
	// revision's spec, consistently. The head is the last revision; history
	// is annotation-carried until #420. An explicit but unknown revision is
	// a 404 (a mistyped URL must not silently show the wrong version).
	revs := templateRevisions(tmpl)
	selRev := 0
	if rv := r.URL.Query().Get("rev"); rv != "" {
		n, err := strconv.Atoi(rv)
		if err != nil || n < 1 || n > len(revs) {
			s.renderErrorStatus(w, r, http.StatusNotFound, "Unknown revision: "+rv)
			return
		}
		selRev = n
	}
	spec := tmpl.Spec
	if selRev > 0 {
		spec = revs[selRev-1].Spec
	}
	historical := selRev > 0 && selRev != len(revs)

	// Inspector node: ?node=<template|prepare|agent|deploy> — the topology
	// nodes link here. Unknown nodes are 404s for the same reason.
	inspectNode := r.URL.Query().Get("node")
	if inspectNode == "" {
		inspectNode = "agent" // the meaty panel is the default
	}
	if inspectNode != "template" && inspectNode != "prepare" && inspectNode != "agent" && inspectNode != "deploy" {
		s.renderErrorStatus(w, r, http.StatusNotFound, "Unknown inspector node: "+inspectNode)
		return
	}

	// Find workflows that use this template (by gate plugin name match).
	var workflows []string
	if wfs, err := s.listAllWorkflows(r); err == nil {
		gateName := tmpl.Spec.Agent.Gate.Plugin.Name
		for _, wf := range wfs {
			wfGate := wf.Spec.Agent.Gate.Plugin.Name
			if wfGate == "" {
				wfGate = "noop"
			}
			if wfGate == gateName || wf.Spec.TemplateRef == name {
				workflows = append(workflows, wf.Name)
			}
		}
	}

	topo := buildTopology(graphForTemplate(spec), nil, s.nodeTypePalette(r.Context()))
	topo.NodeLinks = nodeLinks(selRev) // the frag reads links off the view itself
	prov := templateProvenanceOf(tmpl)
	mayWrite := s.mayWrite(identityFromContext(r.Context()))
	// The cluster-native save path: human-driven templates are editable in
	// place (a CR write), at the head revision only, by a writer who owns
	// the template (the server re-checks the owner gate on the route).
	saveable := mayWrite && !historical && prov.Class == provenanceClusterNative
	// The export target (#1112): Export is the sole UI path into the template
	// repository and promotes the SAVED cluster-native template. Only a
	// document-mode environment source can host a new file (values-mode
	// refuses with 400 naming document-mode) — absent otherwise.
	exportLabel := ""
	if saveable && s.templateSource != nil && s.templateSource.ValuesKey == "" {
		exportLabel = sourceSummaryOf(s.templateSource).Label
	}
	// Revision revert (#1114): a historical revision of a cluster-native
	// template offers "revert to this revision" — a new CR write appending
	// a revision (the ?rev=N switcher machinery is the history).
	revertable := mayWrite && historical && prov.Class == provenanceClusterNative
	data := templateDetailView{
		Name:          tmpl.Name,
		Description:   spec.Description,
		Pipeline:      buildPipelineView(graphForTemplate(spec)),
		PreparePlugin: spec.Prepare.Plugin.Name,
		GateName:      spec.Agent.Gate.Plugin.Name,
		DeployPlugin:  spec.Deploy.Plugin.Name,
		AgentModel:    spec.Agent.Model,
		AgentSkill:    spec.Agent.Skill,
		AgentTools:    spec.Agent.Tools,
		AgentMaxFixes: spec.Agent.MaxFixes,
		AgentTimeout:  spec.Agent.Timeout,
		AgentScope:    spec.Agent.Scope,
		WorkflowCount: len(workflows),
		Workflows:     workflows,
		YAML:          templateYAMLOf(tmpl, spec),
		ModelPath:     tmpl.Name + ".yaml",
		Topology:      topo,
		RevisionCount: len(revs),
		Rev:           selRev,
		RevOptions:    revOptions(revs, selRev),
		InspectNode:   inspectNode,
		Inspect:       inspectFieldsFor(spec, inspectNode, historical),
		Historical:    historical,
		// Propose target (#787/phase 4): the CR's spec.source decides when it
		// carries one (document mode — every repo-delivered template does);
		// the server-level source remains the fallback + transport (APIBase).
		// Neither → nil: the propose surface is absent, not an error.
		Propose: func() *sourceSummary {
			ts, _, err := templateSourceOf(s.templateSource, spec.Source)
			if err != nil {
				return nil
			}
			return sourceSummaryOf(ts)
		}(),
		HasSource: spec.Source != nil,
		MayWrite:  mayWrite,

		Provenance:    prov,
		Saveable:      saveable,
		Editable:      saveable,
		RepoDelivered: prov.Class == provenanceRepoDelivered,
		Revertable:    revertable,
		Authorable:    mayWrite && !historical,
		ExportLabel:   exportLabel,
	}
	s.render(w, r, "pages/template_detail.html", data)
}

// nodeLinks maps each inspector node to its URL on this page (same revision
// context). The topology fragment turns these into per-node links — only
// the template's authoring view navigates.
func nodeLinks(selRev int) map[string]string {
	links := map[string]string{}
	for _, n := range []string{"template", "prepare", "agent", "deploy"} {
		href := "?node=" + n
		if selRev > 0 {
			href += "&rev=" + strconv.Itoa(selRev)
		}
		links[n] = href
	}
	return links
}

// revOptions builds the version-switcher entries: one per revision, head
// last (the live CR spec), the selected one marked. Nil when there is no
// history — a lone "head" entry is noise.
func revOptions(revs []v1alpha1.TemplateRevision, selRev int) []revOption {
	if len(revs) <= 1 {
		return nil
	}
	opts := make([]revOption, 0, len(revs)+1)
	for _, r := range revs {
		isHead := r.Rev == revs[len(revs)-1].Rev
		opt := revOption{
			Rev:         r.Rev,
			Label:       "head",
			Description: r.Description,
			Selected:    r.Rev == selRev || (selRev == 0 && isHead),
		}
		if !isHead {
			opt.Label = fmt.Sprintf("r%d", r.Rev)
		}
		opts = append(opts, opt)
	}
	return opts
}

// inspectFieldsFor renders the inspector panel for one node: the whitelisted
// fields with their values from the selected spec. Historical revisions
// render the panel disabled — the values are what that revision declared.
func inspectFieldsFor(spec v1alpha1.WorkflowTemplateSpec, node string, historical bool) []inspectFieldView {
	out := []inspectFieldView{}
	for _, f := range inspectFields {
		if f.Node != node {
			continue
		}
		v := inspectFieldView{Path: f.Path, Label: f.Label, Kind: f.Kind, Disabled: historical}
		switch f.Path {
		case "description":
			v.Value = spec.Description
		case "prepare.plugin.name":
			v.Value = spec.Prepare.Plugin.Name
		case "agent.enabled":
			// EFFECTIVE value: nil reads as enabled (the compile default).
			v.Value = strconv.FormatBool(spec.Agent.EnabledOrDefault())
		case "agent.model":
			v.Value = spec.Agent.Model
		case "agent.skill":
			v.Value = spec.Agent.Skill
		case "agent.gate.plugin.name":
			v.Value = spec.Agent.Gate.Plugin.Name
		case "agent.maxFixes":
			if spec.Agent.MaxFixes > 0 {
				v.Value = strconv.Itoa(spec.Agent.MaxFixes)
			}
		case "deploy.plugin.name":
			v.Value = spec.Deploy.Plugin.Name
		}
		out = append(out, v)
	}
	return out
}

// templateYAMLOf renders the WorkflowTemplate as its canonical document
// YAML (spec + identity only — see templateDocument) for an explicit spec —
// the version switcher (#419) renders historical revision specs through the
// same document shape. Labels stay the live CR's (identity is not
// revisioned). Marshal failure is a programming error (structs with json
// tags); fall back to an explicitly-marked placeholder instead of panicking.
func templateYAMLOf(tmpl *v1alpha1.WorkflowTemplate, spec v1alpha1.WorkflowTemplateSpec) string {
	doc := templateDocument{
		APIVersion: v1alpha1.SchemeGroupVersion.Identifier(),
		Kind:       "WorkflowTemplate",
		Metadata: templateDocumentMeta{
			Name:      tmpl.Name,
			Namespace: tmpl.Namespace,
			Labels:    tmpl.Labels,
		},
		Spec: spec,
	}
	b, err := yaml.Marshal(doc)
	if err != nil {
		return "# template serialization failed: " + err.Error()
	}
	return string(b)
}

// listAllWorkflows returns all workflows in the namespace (for template usage).
func (s *Server) listAllWorkflows(r *http.Request) ([]v1alpha1.Workflow, error) {
	var list v1alpha1.WorkflowList
	if err := s.k8sClient.List(r.Context(), &list, client.InNamespace(s.namespace)); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// templateNewView is the display model for the new-template authoring page
// (#1087 slice 5b): the skeleton document the client mutates in place plus
// the plugin vocabulary for the palette's pickers.
type templateNewView struct {
	// Document is the skeleton WorkflowTemplate document — the same canonical
	// projection the detail page's island renders, with an empty metadata.name
	// the client fills as the operator types. The island is the single truth;
	// every field on this page is a document mutation.
	Document string
	// PluginsJSON is the plugin vocabulary as a JSON array ("" when the
	// environment offers none — the palette degrades to free-text inputs,
	// never an error page). template.JS: server-marshaled JSON injected
	// VERBATIM into the page's application/json script element — Go's
	// contextual JS escaper would otherwise emit a quoted string literal,
	// and JSON.parse would hand the glue a string, not an array.
	PluginsJSON template.JS
	// ExportLabel names the environment's template source when it is
	// document-mode — the shape Export can use (a new file lands at
	// templates/<name>/template.yaml). Empty = no export surface (unset or
	// values-mode source); the save panel then says what is missing.
	ExportLabel string
}

// handleTemplateNew renders the authoring page for a NEW WorkflowTemplate
// (GET /templates/new, #1087 slice 5b; editing arc #1112). The page hands
// the skeleton document to the client; the only cluster write FROM THE PAGE
// is the Save route's cluster-native WorkflowTemplate CR create
// (POST /templates/new — owner-stamped, provenance labelled) plus the test
// loop's throwaway workflow (POST /workflows specShape, always disabled and
// canvas-test-labelled). Export to the template repository is the explicit
// promotion step on the saved template's page.
func (s *Server) handleTemplateNew(w http.ResponseWriter, r *http.Request) {
	// The page exists to author: a read-only identity has nothing to do here
	// (same posture as the workflow creation form — the library CTA is
	// likewise hidden, #436).
	if !s.mayWrite(identityFromContext(r.Context())) {
		http.Redirect(w, r, "/templates", http.StatusSeeOther)
		return
	}
	label := ""
	if s.templateSource != nil && s.templateSource.ValuesKey == "" {
		label = sourceSummaryOf(s.templateSource).Label
	}
	s.render(w, r, "pages/template_new.html", templateNewView{
		Document:    s.skeletonTemplateDocument(""),
		PluginsJSON: pluginsJSON(s.templatePluginVocabulary(r)),
		ExportLabel: label,
	})
}

// pluginsJSON marshals the vocabulary for the page's embedded
// application/json script element — template.JS (see templateNewView):
// verbatim JSON, not a JS-escaped string literal. A marshal failure
// (impossible for a []string) degrades to the free-text fallback like any
// other absence.
func pluginsJSON(names []string) template.JS {
	if len(names) == 0 {
		return ""
	}
	b, err := json.Marshal(names)
	if err != nil {
		return ""
	}
	return template.JS(b)
}

// pluginVocabularyTimeout bounds the forge call behind the page render: the
// vocabulary is a convenience, never a dependency — the page must render
// (with free-text inputs) even when the forge hangs.
const pluginVocabularyTimeout = 2 * time.Second

// templatePluginVocabulary enumerates the plugin names a new template can
// reference, from two sources UNIONED (deduped, sorted): the live cluster's
// own templates (prepare/gate/deploy plugin names — what the fleet actually
// runs, available everywhere including fixture) and the environment's
// template source plugins/ root (the same root the payload drawer
// whitelists, #1077 slice 3b — repo-layout names the author's repo offers).
// File names minus extension ARE plugin names. Every failure mode — no env
// source, unreachable forge, empty dir — degrades to whatever the other
// leg found, then to nil: the palette renders free-text inputs and says
// so, never an error page.
func (s *Server) templatePluginVocabulary(r *http.Request) []string {
	seen := map[string]bool{}
	names := make([]string, 0, 8)
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	if live, err := s.listTemplates(r); err == nil {
		for _, t := range live {
			add(t.Spec.Prepare.Plugin.Name)
			add(t.Spec.Agent.Gate.Plugin.Name)
			add(t.Spec.Deploy.Plugin.Name)
		}
	}
	if s.templateSource != nil {
		ctx, cancel := context.WithTimeout(r.Context(), pluginVocabularyTimeout)
		defer cancel()
		forge := s.forgeFor(s.templateSource, s.sourceToken)
		entries, err := forge.listDir(ctx, "plugins", s.templateSource.BaseBranch)
		if err == nil {
			for _, e := range entries {
				file := path.Base(e.Path)
				name := strings.TrimSuffix(file, filepath.Ext(file))
				if name == "" || name == "." || name == "/" {
					continue
				}
				add(name)
			}
		}
	}
	sort.Strings(names)
	return names
}
