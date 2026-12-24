package ops

// graph_status.go — the repo's code-graph status (#1139): what is
// ingested for a repo (revisions + counts + stamps + import age) and
// which code-graph workflows watch it (and their latest attempt). The
// store side and the cluster side degrade independently: an unreachable
// API or an unreadable scope is a note on an otherwise valid answer,
// never a reason to invent state.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Harmostes/harmostes/api/v1alpha1"
	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

// graphStatusTemplatePrefix identifies the code-graph workflow
// archetype (templates/code-graph): a watching workflow is one whose
// templateRef names that archetype and whose config.repo names the repo.
const graphStatusTemplatePrefix = "code-graph"

// GraphStatusResult is what graph_status answers: the ingested
// revisions of one repo plus the workflows watching it.
type GraphStatusResult struct {
	Repo      string                `json:"repo"`
	Slug      string                `json:"slug"`
	Revisions []GraphStatusRevision `json:"revisions,omitempty"`
	Watching  []GraphStatusWorkflow `json:"watching,omitempty"`
	// Note carries the honest qualifier: no scope ingested, no watching
	// workflow, or a degraded half (API/attempts unreachable).
	Note string `json:"note,omitempty"`
}

// GraphStatusRevision is one ingested code-graph scope for the repo.
// Revision is the full commit the scope stamped (falling back to SHA12
// for scopes imported before the stamp existed); SHA12 is the scope-key
// pin a graph_query takes.
type GraphStatusRevision struct {
	Scope        string `json:"scope"`
	SHA12        string `json:"sha12"`
	Revision     string `json:"revision,omitempty"`
	Entities     int64  `json:"entities"`
	Relations    int64  `json:"relations"`
	IngestedRepo string `json:"ingestedRepo,omitempty"`
	ImportedAt   string `json:"importedAt,omitempty"`
	Age          string `json:"age,omitempty"`
	// Err is the per-row degrade: an unreadable scope names its failure
	// instead of vanishing from the list.
	Err string `json:"err,omitempty"`
}

// GraphStatusWorkflow is one code-graph workflow watching the repo.
type GraphStatusWorkflow struct {
	Name           string              `json:"name"`
	Template       string              `json:"template,omitempty"`
	Disabled       bool                `json:"disabled,omitempty"`
	TriggerPending bool                `json:"triggerPending,omitempty"`
	LastAttempt    *GraphStatusAttempt `json:"lastAttempt,omitempty"`
}

// GraphStatusAttempt is the newest attempt of a watching workflow.
type GraphStatusAttempt struct {
	Name      string `json:"name"`
	Revision  string `json:"revision,omitempty"`
	Phase     string `json:"phase,omitempty"`
	LastRunAt string `json:"lastRunAt,omitempty"`
}

// GraphStatus answers "what is ingested for this repo and what watches
// it". It never refuses an unknown repo: an empty revision list with a
// Note IS the answer (run the code-graph workflow). Cluster-side state
// degrades cleanly: no client / API error / attempt listing error become
// Notes; the store answer stands.
func (c *Core) GraphStatus(ctx context.Context, repo string) (*GraphStatusResult, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return nil, errors.New("graph status needs a repo — the canonical repo identity (owner/name) whose graph you want to inspect")
	}
	if c.knowledgeDir == "" {
		return nil, errors.New(graphRefusalNoStore)
	}
	res := &GraphStatusResult{Repo: repo, Slug: codegraph.SlugFor(repo)}

	names, err := store.Scopes(ctx, c.knowledgeDir)
	if err != nil {
		return nil, err
	}
	prefix := graphScopePrefix + codegraph.SlugFor(repo) + "-"
	type revInfo struct {
		mod time.Time
		row GraphStatusRevision
	}
	var infos []revInfo
	for _, name := range names {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		row := GraphStatusRevision{Scope: name, SHA12: graphScopeRevision(name)}
		path := filepath.Join(c.knowledgeDir, name+".db")
		info, serr := os.Stat(path)
		if serr != nil {
			row.Err = fmt.Sprintf("cannot stat scope: %v", serr)
			infos = append(infos, revInfo{row: row})
			continue
		}
		mod := info.ModTime().UTC()
		st, oerr := store.OpenReadOnly(ctx, c.knowledgeDir, name)
		if oerr != nil {
			row.Err = fmt.Sprintf("cannot open: %v", oerr)
		} else {
			if stats, sterr := st.Stats(ctx); sterr != nil {
				row.Err = fmt.Sprintf("unreadable: %v", sterr)
			} else {
				row.Entities = stats.Entities
				row.Relations = stats.Relations
			}
			if ents, eerr := st.Entities(ctx, 1); eerr == nil && len(ents) > 0 {
				row.IngestedRepo = ents[0].Attributes["ingested_repo"]
				row.Revision = ents[0].Attributes["revision"]
			}
			_ = st.Close()
		}
		if row.Revision == "" {
			row.Revision = row.SHA12
		}
		row.ImportedAt = mod.Format(time.RFC3339)
		row.Age = age(time.Since(mod))
		infos = append(infos, revInfo{mod: mod, row: row})
	}
	sort.SliceStable(infos, func(i, j int) bool {
		if !infos[i].mod.Equal(infos[j].mod) {
			return infos[i].mod.After(infos[j].mod)
		}
		return infos[i].row.SHA12 > infos[j].row.SHA12
	})
	for _, ri := range infos {
		res.Revisions = append(res.Revisions, ri.row)
	}
	if len(res.Revisions) == 0 {
		res.Note = fmt.Sprintf("no code-graph scope is ingested for repo %q (slug %q) — run the code-graph workflow (push the revision, or trigger it) and query again", repo, res.Slug)
	}

	// Watching workflows — cluster side degrades cleanly.
	if c.c == nil {
		res.Note = graphStatusJoinNote(res.Note, "workflow state unavailable (no cluster client)")
		return res, nil
	}
	var wfs v1alpha1.WorkflowList
	if err := c.c.List(ctx, &wfs, client.InNamespace(c.ns)); err != nil {
		res.Note = graphStatusJoinNote(res.Note, fmt.Sprintf("workflow state unavailable: %v", err))
		return res, nil
	}
	attemptsByWF := map[string]GraphStatusAttempt{}
	attemptsNote := ""
	var atts v1alpha1.AttemptList
	if err := c.c.List(ctx, &atts, client.InNamespace(c.ns)); err != nil {
		attemptsNote = fmt.Sprintf("attempt state unavailable: %v", err)
	} else {
		for i := range atts.Items {
			att := &atts.Items[i]
			s := attemptSummary(att)
			cur, ok := attemptsByWF[s.Workflow]
			if ok && !graphStatusAttemptNewer(s, cur) {
				continue
			}
			attemptsByWF[s.Workflow] = GraphStatusAttempt{
				Name: s.Name, Revision: s.TargetedState, Phase: s.Phase, LastRunAt: s.LastRunAt,
			}
		}
	}
	for i := range wfs.Items {
		wf := &wfs.Items[i]
		if !strings.HasPrefix(wf.Spec.TemplateRef, graphStatusTemplatePrefix) {
			continue
		}
		if graphWorkflowConfigRepo(wf.Spec.Config) != repo {
			continue
		}
		row := GraphStatusWorkflow{
			Name: wf.Name, Template: wf.Spec.TemplateRef,
			Disabled:       wf.Spec.Disabled,
			TriggerPending: wf.Annotations[v1alpha1.TriggerRevisionAnnotation] != "",
		}
		if att, ok := attemptsByWF[wf.Name]; ok {
			a := att
			row.LastAttempt = &a
		}
		res.Watching = append(res.Watching, row)
	}
	sort.SliceStable(res.Watching, func(i, j int) bool { return res.Watching[i].Name < res.Watching[j].Name })
	if len(res.Watching) == 0 {
		res.Note = graphStatusJoinNote(res.Note, fmt.Sprintf("no code-graph workflow watches repo %q — create one in the UI (/workflows/new, template code-graph) and pushes will be ingested", repo))
	}
	res.Note = graphStatusJoinNote(res.Note, attemptsNote)
	return res, nil
}

// graphStatusAttemptNewer orders attempts by (LastRunAt, CreatedAt,
// Name) — RFC3339 strings sort lexically.
func graphStatusAttemptNewer(a AttemptSummary, cur GraphStatusAttempt) bool {
	if a.LastRunAt != cur.LastRunAt {
		return a.LastRunAt > cur.LastRunAt
	}
	return a.Name > cur.Name
}

// graphWorkflowConfigRepo reads the `repo` key of a Workflow's instance
// config (the code-graph scope config: branch + repo). Garbage or an
// absent key is "" — a workflow that does not name this repo.
func graphWorkflowConfigRepo(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var cfg struct {
		Repo string `json:"repo"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return ""
	}
	return strings.TrimSpace(cfg.Repo)
}

// graphStatusJoinNote appends a note sentence to the existing one.
func graphStatusJoinNote(existing, add string) string {
	if add == "" {
		return existing
	}
	if existing == "" {
		return add
	}
	return existing + "; " + add
}
