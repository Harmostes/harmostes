// Payload-file drawer (ADR-0012 canvas amendment, #1077 slice 3b): the
// template repo's own payload files — task text, plugin scripts — surfaced
// read-only on the template detail page. The three-tier model makes these
// files FIRST-CLASS authoring surfaces (the CR's decision fields are the
// small half; the payload is the big half), so the console shows them
// instead of pretending the spec is the whole template.
//
// Read-only by construction: two GET routes over the forge client, roots
// whitelisted (tasks/, plugins/ — the repo conventions the CR's
// taskTemplate/pluginsConfigMapRef point at), paths cleaned and confined.
// Content swaps in via htmx on first expand — nothing is fetched until
// the operator opens a drawer (no page-render latency tax, #551's rule).
package ui

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"path"
	"strings"

	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

// payloadRoots are the repo directories the drawer exposes. Templates that
// lack one render an honest "(absent)" — the repo layout is the template
// author's call, not the console's.
var payloadRoots = []string{"tasks", "plugins"}

// sourceEntryOf is the forge client's directory-listing projection. The
// blob identity rides BOTH host spellings: GitHub's contents array carries
// `sha`, GitLab's repository tree carries `id` — blobSHA() is the one
// reader (Base Revision capture, #1113).
type sourceEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	ID   string `json:"id"`
}

// blobSHA is the entry's content-addressed blob identity ("" when the host
// gave none — a directory, or a truncated listing).
func (e sourceEntry) blobSHA() string {
	if e.SHA != "" {
		return e.SHA
	}
	return e.ID
}

// resolveTemplateSourceForRead resolves the live CR's spec.source into a
// concrete target (the same three-tier resolution the propose bridge uses,
// minus the environment fallback: a template with NO declared source has no
// payload to draw — the absent-surface posture, 501).
func (s *Server) resolveTemplateSourceForRead(ctx context.Context, name string) (*TemplateSource, int, error) {
	var live v1alpha1.WorkflowTemplate
	if err := s.k8sClient.Get(ctx, ctrlclient.ObjectKey{Namespace: s.namespace, Name: name}, &live); err != nil {
		return nil, http.StatusNotFound, err
	}
	if live.Spec.Source == nil {
		return nil, http.StatusNotImplemented, errAbsentSource
	}
	// The ENV source stays in the merge for TRANSPORT (APIBase/token host
	// override) — the CR decides the target, the environment decides how
	// to reach it (the propose bridge's exact contract, #787).
	ts, _, err := templateSourceOf(s.templateSource, live.Spec.Source)
	if err != nil {
		return nil, http.StatusConflict, err
	}
	return ts, 0, nil
}

var errAbsentSource = statusTextError("This template declares no source repository — payload files live in the repo the CR does not name")

// payloadDirOk whitelists drawer roots; anything else is a 400 (the
// traversal class is refused at the door, not escaped at the forge).
func payloadDirOk(dir string) bool {
	for _, r := range payloadRoots {
		if dir == r {
			return true
		}
	}
	return false
}

// payloadPathOk confines file reads to the whitelisted roots: cleaned,
// relative, no parent escapes, no leading slash. `path.Clean("tasks/../x")`
// would smuggle — the prefix check runs on the CLEANED path.
func payloadPathOk(p string) bool {
	c := path.Clean(p)
	if strings.HasPrefix(c, "..") || strings.HasPrefix(c, "/") {
		return false
	}
	for _, r := range payloadRoots {
		if c == r || strings.HasPrefix(c, r+"/") {
			return true
		}
	}
	return false
}

// handleTemplateSourceFiles renders one root's listing as a fragment: the
// <details> element re-rendered with its files inside (htmx swaps the
// summary's outerHTML on first click — once, so expansions don't churn).
func (s *Server) handleTemplateSourceFiles(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	dir := r.URL.Query().Get("dir")
	if !payloadDirOk(dir) {
		s.renderErrorStatus(w, r, http.StatusBadRequest, "dir must be one of tasks|plugins")
		return
	}
	ts, code, err := s.resolveTemplateSourceForRead(r.Context(), name)
	if err != nil {
		s.renderErrorStatus(w, r, code, err.Error())
		return
	}
	forge := s.forgeFor(ts, s.sourceToken)
	entries, err := forge.listDir(r.Context(), dir, ts.BaseBranch)
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot list "+dir+"/ on "+ts.Host+": "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.renderPayloadRoot(w, name, dir, entries)
}

// handleTemplateSourceFile renders one file's content inside its details
// wrapper (open — the click that fetched it implies the intent to read).
func (s *Server) handleTemplateSourceFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	p := r.URL.Query().Get("path")
	if !payloadPathOk(p) {
		s.renderErrorStatus(w, r, http.StatusBadRequest, "path must stay under tasks/ or plugins/")
		return
	}
	ts, code, err := s.resolveTemplateSourceForRead(r.Context(), name)
	if err != nil {
		s.renderErrorStatus(w, r, code, err.Error())
		return
	}
	forge := s.forgeFor(ts, s.sourceToken)
	_, content, err := forge.getFile(r.Context(), p, ts.BaseBranch)
	if err != nil {
		s.renderErrorStatus(w, r, http.StatusBadGateway, "Cannot read "+p+" on "+ts.Host+": "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.renderPayloadFile(w, p, string(content))
}

// renderPayloadRoot / renderPayloadFile — the fragment shapes. data-testid
// hooks live on the details wrappers (registry: payload-root, payload-file,
// payload-content).
func (s *Server) renderPayloadRoot(w http.ResponseWriter, name, dir string, entries []sourceEntry) error {
	var b strings.Builder
	b.WriteString(`<details class="payload-root" data-testid="payload-root" data-root="` + dir + `" open><summary>` + dir + `/</summary>`)
	if len(entries) == 0 {
		b.WriteString(`<p class="ds-empty-text">(` + dir + `/ is absent in this repo)</p>`)
	}
	for _, e := range entries {
		href := "/templates/" + url.PathEscape(name) + "/source-file?path=" + url.QueryEscape(e.Path)
		b.WriteString(`<details class="payload-file" data-testid="payload-file" data-base-sha="` + html.EscapeString(e.blobSHA()) + `"><summary hx-get="` + href + `" hx-trigger="click once" hx-target="this" hx-swap="outerHTML">` + e.Path + `</summary></details>`)
	}
	b.WriteString(`</details>`)
	_, err := w.Write([]byte(b.String()))
	return err
}

func (s *Server) renderPayloadFile(w http.ResponseWriter, p, content string) error {
	var b strings.Builder
	b.WriteString(`<details class="payload-file" data-testid="payload-file" open><summary>` + p + `</summary><pre class="payload-content" data-testid="payload-content">` + html.EscapeString(content) + `</pre></details>`)
	_, err := w.Write([]byte(b.String()))
	return err
}

// statusTextError carries a pre-rendered refusal message whose status code
// the caller assigns (absent-source is 501 by policy, not by error shape).
type statusTextError string

func (e statusTextError) Error() string { return string(e) }
