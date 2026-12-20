package ui

// Base Revision capture + conflict diffs (editing arc #1113, ADR-0012
// amendments 2026-12-16): at editor load the page records the forge blob
// SHA of every file it renders — the template document and every payload
// file. The recorded Base Revision set rides the propose request; a file
// that moved since is a 409 conflict naming the stale files per-file with a
// structured current-vs-base diff, resolved by Re-apply (the default: the
// user's path-addressed edits spliced onto the new file) or Force (the
// whole document applied anyway).
//
// New-file export inherits the check through its existing file-exists
// uniqueness leg (template_export.go) — a new file's base is absence.
// Cluster-native saves need none of this: the apiserver's resourceVersion
// already 409s interleaved CR writes (template_save.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

// baseRevisionTimeout bounds the page-load capture: the Base Revision is a
// safety net, never a dependency — a slow forge degrades to "no base
// recorded" (the proposal still works, just without the conflict check).
const baseRevisionTimeout = 3 * time.Second

// baseRevisions is the recorded Base Revision set: the forge blob SHAs of
// the template document and every payload file the editor rendered.
type baseRevisions struct {
	Path     string            `json:"path,omitempty"`     // the template document path in the repo
	Document string            `json:"document,omitempty"` // blob SHA of the template document
	Files    map[string]string `json:"files,omitempty"`    // payload path → blob SHA
}

// captureBaseRevisions reads the current forge state for the editor's Base
// Revision: the document file's blob SHA plus every file under the payload
// roots (the same roots the drawer renders). A missing payload root is an
// honest absence (the template repo may simply have no plugins/ dir); a
// missing or unreadable document file is an error.
func (s *Server) captureBaseRevisions(ctx context.Context, ts *TemplateSource) (*baseRevisions, error) {
	ctx, cancel := context.WithTimeout(ctx, baseRevisionTimeout)
	defer cancel()
	forge := s.forgeFor(ts, s.sourceToken)
	sha, _, err := forge.getFile(ctx, ts.Path, ts.BaseBranch)
	if err != nil {
		return nil, err
	}
	base := &baseRevisions{Path: ts.Path, Document: sha}
	for _, root := range payloadRoots {
		entries, lerr := forge.listDir(ctx, root, ts.BaseBranch)
		if lerr != nil {
			continue
		}
		for _, e := range entries {
			sha := e.blobSHA()
			if sha == "" {
				continue
			}
			if base.Files == nil {
				base.Files = map[string]string{}
			}
			base.Files[e.Path] = sha
		}
	}
	return base, nil
}

// handleTemplateSourceBase answers the page-load Base Revision read:
// GET /templates/{name}/source-base. The page's JS fetches it on editor
// load and sends the SHAs with the propose request (and per-file payload
// edits). Guard: mayWrite (the set exists only for the propose flow), then
// the same target resolution as the propose route.
func (s *Server) handleTemplateSourceBase(w http.ResponseWriter, r *http.Request) {
	id := identityFromContext(r.Context())
	if !s.mayWrite(id) {
		http.Error(w, "403 Forbidden — this identity may not propose template changes", http.StatusForbidden)
		return
	}
	name := r.PathValue("name")
	var live v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(r.Context(), client.ObjectKey{Namespace: s.namespace, Name: name}, &live); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "Template not found: "+name, http.StatusNotFound)
			return
		}
		http.Error(w, "Failed to load template: "+err.Error(), http.StatusInternalServerError)
		return
	}
	ts, _, err := templateSourceOf(s.templateSource, live.Spec.Source)
	if err != nil {
		code := http.StatusNotImplemented
		if live.Spec.Source != nil {
			code = http.StatusConflict // a DECLARED source that cannot serve is the template's defect
		}
		http.Error(w, err.Error(), code)
		return
	}
	base, err := s.captureBaseRevisions(r.Context(), ts)
	if err != nil {
		http.Error(w, "Cannot read "+ts.Host+" source: "+err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(base)
}

// docConflictDiff renders the upstream change as a structured document diff
// (current-vs-base): the base blob (fetched by the recorded Base Revision
// SHA) against the current file's spec, canonicalised so only semantic
// changes show. Best-effort: a missing blob degrades to no diff lines — the
// conflict itself (per-file status + SHAs) never depends on it.
func docConflictDiff(ctx context.Context, forge forgeClient, documentMode bool, valuesKey, name, baseSHA string, currentSpec v1alpha1.WorkflowTemplateSpec) []diffLine {
	if baseSHA == "" {
		return nil
	}
	baseRaw, err := forge.getBlob(ctx, baseSHA)
	if err != nil {
		return nil
	}
	var baseSpec v1alpha1.WorkflowTemplateSpec
	if documentMode {
		var doc templateDocument
		if err := sigsyaml.Unmarshal(baseRaw, &doc); err != nil {
			return nil
		}
		baseSpec = doc.Spec
	} else {
		spec, serr := currentValuesSpec(string(baseRaw), valuesKey, name)
		if serr != nil {
			return nil
		}
		baseSpec = spec
	}
	return lineDiff(canonicalSpecYAML(baseSpec), canonicalSpecYAML(currentSpec))
}

// specOfUpdated re-extracts the template spec from a spliced file — the MR
// body's "new side": the committed result, not the raw proposal. For
// Re-apply the merged file carries upstream values on untouched paths, so
// the review diff must show the merged spec, not the proposed document.
func specOfUpdated(updated string, documentMode bool, valuesKey, name string) (v1alpha1.WorkflowTemplateSpec, error) {
	var spec v1alpha1.WorkflowTemplateSpec
	if documentMode {
		var doc templateDocument
		if err := sigsyaml.Unmarshal([]byte(updated), &doc); err != nil {
			return spec, fmt.Errorf("decode spliced document: %w", err)
		}
		return doc.Spec, nil
	}
	return currentValuesSpec(updated, valuesKey, name)
}

// proposalSplice is the splice engine shared by the normal, Force, and
// Re-apply paths: the MINIMAL set of leaf-addressed edits turning the
// splice base into the proposal (#1077 slice 1), applied onto the current
// file. Review diffs show exactly the edited fields, in the file's own
// order — the whole-spec rewrite (and its reorder noise, live on
// templates#3) is gone. The caller picks the base: Force/normal pass the
// CURRENT file's spec (the proposed document wins), Re-apply passes the
// editor's BASE document (the user's edits splice onto the new file, so
// upstream changes to untouched paths survive). An empty patch set is the
// semantic no-op (len(patches) == 0 with a nil error).
func proposalSplice(currentRaw string, rootPath []string, baseSpec, proposed v1alpha1.WorkflowTemplateSpec) (string, []specPatch, error) {
	patches := specDiff(baseSpec, proposed)
	if len(patches) == 0 {
		return "", patches, nil
	}
	updated, err := applySpecPatches(currentRaw, rootPath, patches)
	if err != nil {
		return "", patches, err
	}
	return updated, patches, nil
}
