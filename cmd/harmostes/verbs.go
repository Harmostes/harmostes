package main

// Verb implementations, routed by the registry-driven dispatcher
// (resource.go). Structure is generated; these bodies are semantics.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Harmostes/harmostes/internal/ops"
)

func routeVerb(ctx context.Context, noun, verb string, core *ops.Core, g globals, positional []string, tail int64, timeout, interval time.Duration, stdout, stderr io.Writer) int {
	switch noun + " " + verb {
	case "workflow list":
		return verbWorkflowList(ctx, core, g, stdout, stderr)
	case "workflow get":
		return verbWorkflowGet(ctx, core, g, positional[0], stdout, stderr)
	case "workflow trigger":
		return verbWorkflowTrigger(ctx, core, positional[0], stdout, stderr)
	case "attempt list":
		w := ""
		if len(positional) == 1 {
			w = positional[0]
		}
		return verbAttemptList(ctx, core, g, w, stdout, stderr)
	case "attempt get":
		return verbAttemptGet(ctx, core, g, positional[0], stdout, stderr)
	case "attempt logs":
		return verbAttemptLogs(ctx, core, g, positional[0], positional[1], tail, stdout, stderr)
	case "attempt wait":
		return verbAttemptWait(ctx, core, g, positional[0], timeout, interval, stdout, stderr)
	case "template list":
		return verbTemplateList(ctx, core, g, stdout, stderr)
	case "template get":
		return verbTemplateGet(ctx, core, g, positional[0], stdout, stderr)
	case "connectionprofile list":
		return verbConnectionProfileList(ctx, core, g, stdout, stderr)
	case "connectionprofile get":
		return verbConnectionProfileGet(ctx, core, g, positional[0], stdout, stderr)
	case "agentprofile list":
		return verbAgentProfileList(ctx, core, g, stdout, stderr)
	case "graph query":
		return verbGraphQuery(ctx, core, g, positional, stdout, stderr)
	case "graph context":
		return verbGraphContext(ctx, core, g, positional, stdout, stderr)
	case "graph diff":
		return verbGraphDiff(ctx, core, g, positional, stdout, stderr)
	case "graph gc":
		return verbGraphGC(ctx, core, g, positional, stdout, stderr)
	case "graph status":
		return verbGraphStatus(ctx, core, g, positional, stdout, stderr)
	case "agentprofile get":
		return verbAgentProfileGet(ctx, core, g, positional[0], stdout, stderr)
	default:
		// unreachable: the dispatcher validated noun+verb against the registry
		return fail(stderr, context.Canceled)
	}
}

func verbWorkflowList(ctx context.Context, core *ops.Core, g globals, stdout, stderr io.Writer) int {
	ws, err := core.ListWorkflows(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, ws)
	}
	printWorkflowsTable(stdout, ws)
	return 0
}

func verbWorkflowGet(ctx context.Context, core *ops.Core, g globals, name string, stdout, stderr io.Writer) int {
	w, err := core.GetWorkflow(ctx, name)
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, w)
	}
	printWorkflowDetail(stdout, w)
	return 0
}

func verbWorkflowTrigger(ctx context.Context, core *ops.Core, name string, stdout, stderr io.Writer) int {
	rev, err := core.TriggerWorkflow(ctx, name)
	if err != nil {
		return fail(stderr, err)
	}
	sayf(stdout, "trigger armed: %s (revision %s)\nthe controller consumes it on its next sync; `workflow get` shows triggerPending until then\n", name, rev)
	return 0
}

func verbAttemptList(ctx context.Context, core *ops.Core, g globals, workflow string, stdout, stderr io.Writer) int {
	as, err := core.ListAttempts(ctx, workflow)
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, as)
	}
	printAttemptsTable(stdout, as)
	return 0
}

func verbAttemptGet(ctx context.Context, core *ops.Core, g globals, name string, stdout, stderr io.Writer) int {
	a, err := core.GetAttempt(ctx, name)
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, a)
	}
	printAttemptDetail(stdout, a)
	return 0
}

func verbAttemptLogs(ctx context.Context, core *ops.Core, g globals, attempt, run string, tail int64, stdout, stderr io.Writer) int {
	lr, err := core.AttemptLogs(ctx, attempt, run, tail)
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, lr)
	}
	if lr.PodGone {
		sayf(stdout, "%s\n", lr.Note)
		return 0
	}
	if lr.ExitCode != nil {
		sayf(stdout, "# pod %s (container %s, exit %d)\n", lr.Pod, lr.Container, *lr.ExitCode)
	} else {
		sayf(stdout, "# pod %s (container %s)\n", lr.Pod, lr.Container)
	}
	say(stdout, lr.Text)
	return 0
}

func verbAttemptWait(ctx context.Context, core *ops.Core, g globals, name string, timeout, interval time.Duration, stdout, stderr io.Writer) int {
	d, err := core.WaitAttempt(ctx, name, timeout, interval)
	if err != nil {
		// A wait timeout still carries state worth seeing.
		if d != nil && g.output == "json" {
			_ = printJSON(stdout, d)
		}
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, d)
	}
	sayf(stdout, "attempt %s: %s", d.Name, d.Phase)
	if d.Message != "" {
		sayf(stdout, " — %s", d.Message)
	}
	sayln(stdout, "")
	return 0
}

func verbTemplateList(ctx context.Context, core *ops.Core, g globals, stdout, stderr io.Writer) int {
	ts, err := core.ListTemplates(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, ts)
	}
	printTemplatesTable(stdout, ts)
	return 0
}

func verbTemplateGet(ctx context.Context, core *ops.Core, g globals, name string, stdout, stderr io.Writer) int {
	t, err := core.GetTemplate(ctx, name)
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, t)
	}
	printTemplateDetail(stdout, t)
	return 0
}

func verbConnectionProfileList(ctx context.Context, core *ops.Core, g globals, stdout, stderr io.Writer) int {
	ps, err := core.ListConnectionProfiles(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, ps)
	}
	printConnectionProfilesTable(stdout, ps)
	return 0
}

func verbConnectionProfileGet(ctx context.Context, core *ops.Core, g globals, name string, stdout, stderr io.Writer) int {
	p, err := core.GetConnectionProfile(ctx, name)
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, p)
	}
	printConnectionProfileDetail(stdout, p)
	return 0
}

func verbAgentProfileList(ctx context.Context, core *ops.Core, g globals, stdout, stderr io.Writer) int {
	as, err := core.ListAgentProfiles(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, as)
	}
	printAgentProfilesTable(stdout, as)
	return 0
}

func verbAgentProfileGet(ctx context.Context, core *ops.Core, g globals, name string, stdout, stderr io.Writer) int {
	a, err := core.GetAgentProfile(ctx, name)
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, a)
	}
	printAgentProfileDetail(stdout, a)
	return 0
}

// verbGraphQuery — the SHA-pinned code-graph query (KS-8). Positionals:
// <repo> <sha> [op]; flags --target/--limit/--reverse carry the rest.
func verbGraphQuery(ctx context.Context, core *ops.Core, g globals, positional []string, stdout, stderr io.Writer) int {
	in := ops.GraphQueryInput{
		Target:    g.graphTarget,
		Limit:     g.graphLimit,
		Reverse:   g.graphReverse,
		Depth:     g.graphDepth,
		To:        g.graphTo,
		Kinds:     splitCSV(g.graphKinds),
		Budget:    g.graphBudget,
		Files:     splitCSV(g.graphFiles),
		TestsOnly: g.graphTestsOnly,
	}
	if len(positional) > 0 {
		in.Repo = positional[0]
	}
	if len(positional) > 1 {
		in.SHA = positional[1]
	}
	if len(positional) > 2 {
		in.Op = positional[2]
	}
	// `graph query <repo> <sha> <op> <target>`: the op's target may ride
	// the command line positionally (the context form the docs show) —
	// --target still wins when both are given.
	if len(positional) > 3 && in.Target == "" {
		in.Target = positional[3]
	}
	res, err := core.GraphQuery(ctx, in)
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		if code := printJSON(stdout, res); code != 0 {
			return code
		}
	} else {
		printGraphQueryTable(stdout, res)
	}
	// --fail turns op=cycles into a CI gate: the answer is printed, the
	// exit code carries the verdict (the ops core stays exit-code-free).
	if g.graphFail && res.Op == ops.GraphOpCycles && len(res.Cycles) > 0 {
		sayf(stderr, "cycles: %d found (--fail)\n", len(res.Cycles))
		return 1
	}
	return 0
}

// verbGraphStatus — `graph status <repo>`: what is ingested for the
// repo and what watches it. The store side and the cluster side degrade
// independently (their notes ride the same answer).
func verbGraphStatus(ctx context.Context, core *ops.Core, g globals, positional []string, stdout, stderr io.Writer) int {
	if len(positional) != 1 {
		return usageError(stderr, nounUsage("graph"), "graph status needs <repo>")
	}
	res, err := core.GraphStatus(ctx, positional[0])
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, res)
	}
	sayf(stdout, "repo %s (slug %s)", res.Repo, res.Slug)
	if len(res.Revisions) == 0 {
		sayf(stdout, "  no revisions ingested")
	}
	for _, r := range res.Revisions {
		if r.Err != "" {
			sayf(stdout, "  %s %s — unreadable: %s", r.SHA12, r.Scope, r.Err)
			continue
		}
		rev := r.SHA12
		if r.Revision != "" && r.Revision != r.SHA12 {
			rev = r.SHA12 + " (" + r.Revision + ")"
		}
		stamp := r.IngestedRepo
		if stamp == "" {
			stamp = "unstamped"
		}
		sayf(stdout, "  %s  entities=%d relations=%d  imported %s  stamped=%s",
			rev, r.Entities, r.Relations, r.Age, stamp)
	}
	if len(res.Watching) == 0 && !strings.Contains(res.Note, "workflow state unavailable") {
		sayf(stdout, "  no code-graph workflow watches this repo")
	}
	for _, w := range res.Watching {
		state := "watching"
		if w.Disabled {
			state = "disabled"
		}
		if w.TriggerPending {
			state += " trigger-pending"
		}
		line := fmt.Sprintf("  workflow %s (template %s, %s)", w.Name, w.Template, state)
		if w.LastAttempt != nil {
			line += fmt.Sprintf(" · last attempt %s %s", w.LastAttempt.Name, w.LastAttempt.Phase)
			if w.LastAttempt.Revision != "" {
				line += " @" + w.LastAttempt.Revision
			}
		} else {
			line += " · no attempts yet"
		}
		sayf(stdout, "%s", line)
	}
	if res.Note != "" {
		sayf(stdout, "note: %s", res.Note)
	}
	return 0
}

// verbGraphDiff — `graph diff <repo> <shaA> <shaB>`: CLI sugar over
// op=diff (the revision-to-revision set difference).
func verbGraphDiff(ctx context.Context, core *ops.Core, g globals, positional []string, stdout, stderr io.Writer) int {
	if len(positional) != 3 {
		return usageError(stderr, nounUsage("graph"), "graph diff needs <repo> <shaA> <shaB>")
	}
	res, err := core.GraphQuery(ctx, ops.GraphQueryInput{
		Repo:  positional[0],
		SHA:   positional[1],
		Op:    ops.GraphOpDiff,
		To:    positional[2],
		Limit: g.graphLimit,
	})
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, res)
	}
	printGraphQueryTable(stdout, res)
	return 0
}

// verbGraphGC — `graph gc --keep N [--repo X] [--dry-run]`: the
// retention pass. The keep count is a deployment decision (k8s-config):
// the flag wins, then HARMOSTES_KNOWLEDGE_RETENTION_KEEP, and an absent
// value REFUSES — the kernel ships no default that could silently
// delete. Output lines mirror the mutations audit register (`gc removed
// scope=<name> bytes=<n>`; dry-run prints `gc would remove ...`).
func verbGraphGC(ctx context.Context, core *ops.Core, g globals, positional []string, stdout, stderr io.Writer) int {
	if len(positional) != 0 {
		return usageError(stderr, nounUsage("graph"), "graph gc takes no positional args — use --repo/--keep/--dry-run")
	}
	keep := g.graphKeep
	if keep == 0 {
		if env := strings.TrimSpace(os.Getenv("HARMOSTES_KNOWLEDGE_RETENTION_KEEP")); env != "" {
			n, err := strconv.Atoi(env)
			if err != nil {
				return fail(stderr, fmt.Errorf("HARMOSTES_KNOWLEDGE_RETENTION_KEEP=%q is not a number", env))
			}
			keep = n
		}
	}
	if keep == 0 {
		return fail(stderr, errors.New("keep is required — pass --keep N or set HARMOSTES_KNOWLEDGE_RETENTION_KEEP (the k8s-config CronJob's decision value); the kernel ships no retention default"))
	}
	res, err := core.GraphGC(ctx, ops.GraphGCInput{Repo: g.graphRepo, Keep: keep, DryRun: g.graphDryRun})
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, res)
	}
	for _, s := range res.Scopes {
		switch {
		case s.Removed && res.DryRun:
			sayf(stdout, "gc would remove scope=%s bytes=%d\n", s.Scope, s.SizeBytes)
		case s.Removed:
			sayf(stdout, "gc removed scope=%s bytes=%d\n", s.Scope, s.SizeBytes)
		case s.Protected:
			sayf(stdout, "gc kept scope=%s bytes=%d protected=mid-attempt\n", s.Scope, s.SizeBytes)
		default:
			sayf(stdout, "gc kept scope=%s bytes=%d\n", s.Scope, s.SizeBytes)
		}
	}
	if res.DryRun {
		sayf(stdout, "gc plan: %d scope(s) inspected, %d to remove, %d bytes to reclaim (keep %d, dry-run)\n",
			len(res.Scopes), res.Removed, res.ReclaimedBytes, res.Keep)
	} else {
		sayf(stdout, "gc: %d scope(s) inspected, %d removed, %d bytes reclaimed (keep %d)\n",
			len(res.Scopes), res.Removed, res.ReclaimedBytes, res.Keep)
	}
	return 0
}

// verbGraphContext — the bounded neighbourhood dossier (`graph context
// <repo> <sha> <target>`): CLI sugar over the SAME GraphQuery the
// `graph query ... context` form and the MCP tools call.
func verbGraphContext(ctx context.Context, core *ops.Core, g globals, positional []string, stdout, stderr io.Writer) int {
	if len(positional) != 3 {
		return usageError(stderr, nounUsage("graph"), "graph context needs <repo> <sha> <target>")
	}
	res, err := core.GraphQuery(ctx, ops.GraphQueryInput{
		Repo:   positional[0],
		SHA:    positional[1],
		Op:     ops.GraphOpContext,
		Target: positional[2],
		Depth:  g.graphDepth,
		Kinds:  splitCSV(g.graphKinds),
		Budget: g.graphBudget,
	})
	if err != nil {
		return fail(stderr, err)
	}
	if g.output == "json" {
		return printJSON(stdout, res)
	}
	printGraphQueryTable(stdout, res)
	return 0
}

// printGraphQueryTable renders the answer in the table register: identity
// header (provenance is agent-visible), then the op's rows.
func printGraphQueryTable(stdout io.Writer, r *ops.GraphQueryResult) {
	sayf(stdout, "scope %s · %s@%s · op %s", r.Scope, r.Repo, r.Revision, r.Op)
	if r.KindCounts != nil {
		kinds := make([]string, 0, len(r.KindCounts))
		for k := range r.KindCounts {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		parts := make([]string, 0, len(kinds))
		for _, k := range kinds {
			parts = append(parts, fmt.Sprintf("%s×%d", k, r.KindCounts[k]))
		}
		sayf(stdout, "entities: %s", strings.Join(parts, ", "))
		rk := make([]string, 0, len(r.RelationKindCounts))
		for k := range r.RelationKindCounts {
			rk = append(rk, k)
		}
		sort.Strings(rk)
		parts = parts[:0]
		for _, k := range rk {
			parts = append(parts, fmt.Sprintf("%s×%d", k, r.RelationKindCounts[k]))
		}
		sayf(stdout, "relations: %s", strings.Join(parts, ", "))
	}
	for _, e := range r.Entities {
		loc := ""
		if e.File != "" {
			loc = fmt.Sprintf(" (%s:%d)", e.File, e.Line)
		}
		extra := ""
		if e.Hops > 0 {
			extra += fmt.Sprintf(" hops=%d", e.Hops)
		}
		if e.Reason != "" {
			extra += " " + e.Reason
		}
		sayf(stdout, "  %s %s %s%s%s", e.Kind, e.Name, shortID(e.ID), loc, extra)
	}
	for _, c := range r.Cycles {
		parts := make([]string, 0, len(c.Entities))
		for _, e := range c.Entities {
			parts = append(parts, e.Name+" "+shortID(e.ID))
		}
		sayf(stdout, "  cycle: %s", strings.Join(parts, " -> "))
	}
	if r.Diff != nil {
		d := r.Diff
		sayf(stdout, "diff %s -> %s", d.From, d.To)
		for _, e := range d.AddedEntities {
			sayf(stdout, "  + %s %s %s", e.Kind, e.Name, shortID(e.ID))
		}
		for _, e := range d.RemovedEntities {
			sayf(stdout, "  - %s %s %s", e.Kind, e.Name, shortID(e.ID))
		}
		for _, ed := range d.AddedEdges {
			sayf(stdout, "  + %s --%s--> %s", shortID(ed.From), ed.Kind, shortID(ed.To))
		}
		for _, ed := range d.RemovedEdges {
			sayf(stdout, "  - %s --%s--> %s", shortID(ed.From), ed.Kind, shortID(ed.To))
		}
	}
	if r.Entity != nil {
		e := r.Entity
		loc := ""
		if e.File != "" {
			loc = fmt.Sprintf(" (%s:%d)", e.File, e.Line)
		}
		sayf(stdout, "%s %s %s%s", e.Kind, e.Name, shortID(e.ID), loc)
		if e.Description != "" {
			sayf(stdout, "  %s", e.Description)
		}
	}
	for _, st := range r.Steps {
		sayf(stdout, "  %s --%s--> %s", shortID(st.From), st.Kind, shortID(st.To))
	}
	for _, ed := range r.Edges {
		sayf(stdout, "  %s --%s--> %s", shortID(ed.From), ed.Kind, shortID(ed.To))
	}
	if r.Context != nil {
		c := r.Context
		if c.Subject != nil {
			loc := ""
			if c.Subject.File != "" {
				loc = fmt.Sprintf(" (%s:%d)", c.Subject.File, c.Subject.Line)
			}
			sayf(stdout, "context %s %s %s%s", c.Subject.Kind, c.Subject.Name, shortID(c.Subject.ID), loc)
		}
		for _, g := range c.Groups {
			sayf(stdout, "  %s %s:", g.Direction, g.Kind)
			for _, e := range g.Entities {
				loc := ""
				if e.File != "" {
					loc = fmt.Sprintf(" (%s:%d)", e.File, e.Line)
				}
				sayf(stdout, "    %s %s %s%s", e.Kind, e.Name, shortID(e.ID), loc)
			}
		}
		sayf(stdout, "  budget %d/%d chars", c.UsedChars, c.Budget)
		if c.Truncated {
			sayf(stdout, "  truncated: %s", c.TruncatedReason)
		}
	}
	if r.Note != "" {
		sayf(stdout, "note: %s", r.Note)
	}
	if r.Truncated {
		sayf(stdout, "… output capped (raise --limit, max 200)")
	}
}

// splitCSV splits a comma-separated flag value, dropping empties (an
// unset flag is the empty list, not [""]).
func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// shortID renders a content-hash id for humans: head + enough tail to
// stay greppable.
func shortID(id string) string {
	if len(id) <= 16 {
		return id
	}
	return id[:8] + "…" + id[len(id)-4:]
}
