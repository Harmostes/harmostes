package ops

// graph_gc.go — Knowledge Scope retention (#1137): the `graph gc` verb
// behind the CLI and the MCP tool. Every push creates a new immutable
// code-graph scope file (`/knowledge/codegraph-<slug>-<sha12>.db`);
// nothing pruned them. This removes the oldest scopes per repo, keeping
// the newest N.
//
// Decision values live in k8s-config (invariant 3): the keep count comes
// from the caller (--keep / HARMOSTES_KNOWLEDGE_RETENTION_KEEP, supplied
// by the scheduled manifest there). The kernel ships no retention
// default that could silently delete — only a safe ceiling.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/codegraph"
	"github.com/Harmostes/harmostes/internal/knowledge/store"
)

const (
	// graphGCKeepMax is the SAFE CEILING: a keep above it refuses. The
	// value itself is a deployment decision (k8s-config), never a kernel
	// default.
	graphGCKeepMax = 500
	// graphScopePrefix mirrors the importer's scope prefix
	// (ScopeFor folds codegraph-<slug>-<sha12>); the GC only ever
	// considers code-graph scopes, never wiki scopes.
	graphScopePrefix = "codegraph-"
)

// GraphGCInput is one retention pass. Keep is REQUIRED (>= 1, <= the
// safe ceiling); Repo optionally narrows the pass to one repo (the
// canonical identity, its scope slug, or the slug fold); DryRun prints
// the plan and deletes nothing.
type GraphGCInput struct {
	Repo   string
	Keep   int
	DryRun bool
}

// GraphGCScope is one code-graph scope as the GC saw it. Removed marks
// the scopes designated for deletion (in a dry run: the plan — no file
// is touched); Protected marks a scope whose revision has an active
// (non-terminal) attempt — it is kept regardless of rank.
type GraphGCScope struct {
	Scope      string `json:"scope"`
	Repo       string `json:"repo,omitempty"`
	Revision   string `json:"revision"`
	SizeBytes  int64  `json:"sizeBytes"`
	ImportedAt string `json:"importedAt"` // scope file mtime, RFC3339 UTC
	Kept       bool   `json:"kept"`
	Removed    bool   `json:"removed,omitempty"`
	Protected  bool   `json:"protected,omitempty"`
}

// GraphGCResult is the retention plan/outcome. Removed counts the
// scopes marked Removed (in a dry run, the plan; nothing is deleted);
// ReclaimedBytes is the bytes those removals free.
type GraphGCResult struct {
	Keep           int            `json:"keep"`
	DryRun         bool           `json:"dryRun"`
	Scopes         []GraphGCScope `json:"scopes"`
	Removed        int            `json:"removed"`
	ReclaimedBytes int64          `json:"reclaimedBytes"`
}

// GraphGC runs one retention pass over the co-located Knowledge Store.
// Scopes are grouped by repo (the unfolded ingested_repo stamp; legacy
// unstamped scopes fall back to their slug), ordered newest import
// first (scope file mtime — the durable write-side timestamp — with the
// revision as tie-break), and everything past Keep is removed. A scope
// whose revision has an active attempt is kept regardless of rank. The
// pass REFUSES when a group cannot prove it would keep at least one
// scope, and refuses to plan over an unreadable scope (never act blind).
func (c *Core) GraphGC(ctx context.Context, in GraphGCInput) (*GraphGCResult, error) {
	if c.knowledgeDir == "" {
		return nil, errors.New("graph gc needs a co-located Knowledge Store — set HARMOSTES_KNOWLEDGE_DIR (the knowledge PVC mount) or --knowledge-root")
	}
	if in.Keep < 1 {
		return nil, fmt.Errorf("keep must be >= 1 (got %d) — retention is a deployment decision value (k8s-config), never a kernel default", in.Keep)
	}
	if in.Keep > graphGCKeepMax {
		return nil, fmt.Errorf("keep must be <= %d (got %d) — the kernel's safe ceiling for retention", graphGCKeepMax, in.Keep)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Mid-attempt revisions are protected. Best effort: an unavailable
	// API protects nothing (and nothing is marked protected).
	protected := map[string]bool{}
	if c.c != nil {
		if atts, err := c.ListAttempts(ctx, ""); err == nil {
			for _, a := range atts {
				switch a.Phase {
				case "validated", "superseded", "failed":
					continue
				}
				if rev := strings.ToLower(strings.TrimSpace(a.TargetedState)); rev != "" {
					protected[rev] = true
				}
			}
		}
	}

	names, err := store.Scopes(ctx, c.knowledgeDir)
	if err != nil {
		return nil, err
	}

	type scopeInfo struct {
		row       GraphGCScope
		mod       time.Time
		path      string
		slug      string
		repo      string
		protected bool
	}
	var infos []*scopeInfo
	for _, name := range names {
		if !strings.HasPrefix(name, graphScopePrefix) {
			continue
		}
		revision := graphScopeRevision(name)
		slug := graphScopeSlug(name)
		path := filepath.Join(c.knowledgeDir, name+".db")
		info, serr := os.Stat(path)
		if serr != nil {
			return nil, fmt.Errorf("graph gc: scope %q cannot be stat'ed: %v", name, serr)
		}
		st, oerr := store.OpenReadOnly(ctx, c.knowledgeDir, name)
		if oerr != nil {
			return nil, fmt.Errorf("graph gc: code-graph scope %q cannot be opened: %v — refusing to plan GC over an unreadable scope", name, oerr)
		}
		ents, eerr := st.Entities(ctx, 1)
		_ = st.Close()
		if eerr != nil {
			return nil, fmt.Errorf("graph gc: code-graph scope %q is unreadable: %v — refusing to plan GC over an unreadable scope", name, eerr)
		}
		repo := ""
		if len(ents) > 0 {
			repo = ents[0].Attributes["ingested_repo"]
		}
		if in.Repo != "" && in.Repo != repo && in.Repo != slug && (repo == "" || in.Repo != codegraph.SlugFor(repo)) {
			continue
		}
		infos = append(infos, &scopeInfo{
			row: GraphGCScope{
				Scope: name, Repo: repo, Revision: revision,
				SizeBytes: info.Size(), ImportedAt: info.ModTime().UTC().Format(time.RFC3339),
			},
			mod: info.ModTime().UTC(), path: path, slug: slug, repo: repo,
			protected: graphRevisionProtected(revision, protected),
		})
	}

	groups := map[string][]*scopeInfo{}
	for _, si := range infos {
		key := si.repo
		if key == "" {
			key = si.slug
		}
		groups[key] = append(groups[key], si)
	}
	groupKeys := make([]string, 0, len(groups))
	for k := range groups {
		groupKeys = append(groupKeys, k)
	}
	sort.Strings(groupKeys)
	for _, k := range groupKeys {
		g := groups[k]
		sort.SliceStable(g, func(i, j int) bool {
			if !g[i].mod.Equal(g[j].mod) {
				return g[i].mod.After(g[j].mod)
			}
			return g[i].row.Revision > g[j].row.Revision
		})
		kept := 0
		for i, si := range g {
			si.row.Kept = i < in.Keep || si.protected
			if si.protected {
				si.row.Protected = true
			}
			if si.row.Kept {
				kept++
			} else {
				si.row.Removed = true
			}
		}
		if kept == 0 {
			return nil, fmt.Errorf("graph gc: refusing — keep %d would drop the only scope(s) for repo %q", in.Keep, k)
		}
	}

	sort.SliceStable(infos, func(i, j int) bool {
		ki, kj := infos[i].repo, infos[j].repo
		if ki == "" {
			ki = infos[i].slug
		}
		if kj == "" {
			kj = infos[j].slug
		}
		if ki != kj {
			return ki < kj
		}
		if !infos[i].mod.Equal(infos[j].mod) {
			return infos[i].mod.After(infos[j].mod)
		}
		return infos[i].row.Revision > infos[j].row.Revision
	})

	res := &GraphGCResult{Keep: in.Keep, DryRun: in.DryRun}
	for _, si := range infos {
		row := si.row
		if row.Removed {
			if !in.DryRun {
				if err := graphRemoveScopeFile(si.path); err != nil {
					return nil, fmt.Errorf("graph gc: remove scope %q: %w", row.Scope, err)
				}
			}
			res.Removed++
			res.ReclaimedBytes += row.SizeBytes
		}
		res.Scopes = append(res.Scopes, row)
	}
	return res, nil
}

// graphRemoveScopeFile deletes one scope file and any SQLite sidecars
// (the scope is immutable and re-importable from a push; nothing else
// references it).
func graphRemoveScopeFile(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// graphScopeRevision splits the revision suffix off a codegraph scope
// name (the ShortSHA the importer folded in).
func graphScopeRevision(scope string) string {
	name := strings.TrimPrefix(scope, graphScopePrefix)
	if i := strings.LastIndex(name, "-"); i >= 0 {
		return name[i+1:]
	}
	return name
}

// graphScopeSlug is the slug fold part of a codegraph scope name.
func graphScopeSlug(scope string) string {
	name := strings.TrimPrefix(scope, graphScopePrefix)
	if i := strings.LastIndex(name, "-"); i >= 0 {
		return name[:i]
	}
	return name
}

// graphRevisionProtected reports whether a scope's revision prefix-matches
// any active attempt's targeted revision (either direction: the attempt
// may carry a short or full SHA).
func graphRevisionProtected(revision string, protected map[string]bool) bool {
	if revision == "" {
		return false
	}
	for p := range protected {
		if strings.HasPrefix(p, revision) || strings.HasPrefix(revision, p) {
			return true
		}
	}
	return false
}
