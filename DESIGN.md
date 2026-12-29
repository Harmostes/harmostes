# Design

## Visual Theme

**Operations console** — the visual language of k8s control-plane tooling: `kubectl -o wide` density with ergonomic finishing. Neutral graphite surfaces, monospace identifiers, status color as the only expressive device. The direction is deliberately copied from the orchestration canon (Argo Workflows, Temporal, Conductor, GitHub Actions) at the operator's direction: one row per execution, status chip first, nothing decorative.

Dark is the default theme (operators on consoles); a tuned light theme ships alongside via the toggle (`html.dark`).

## Color Palette (OKLCH)

Neutral ground, one blue accent, four semantic status hues. Everything else is grayscale.

- **Ground (dark):** bg `oklch(14.5% 0.006 250)`, elevated `17.5%`, tertiary `22%`
- **Ground (light):** bg `oklch(97% 0.002 250)`, elevated white
- **Foreground:** fg `oklch(92% 0.004 250)` / muted `64%` (dark); ink `21%` / muted `47%` (light)
- **Border:** `27%` (dark), `90%` (light) — hairlines, 1px
- **Accent (interactive):** blue `oklch(0.68 0.14 250)` dark / `0.55 0.16 253` light — links, active nav, running state
- **Status:** success `oklch(0.72 0.15 152)`, warning `oklch(0.78 0.14 80)`, danger `oklch(0.68 0.18 25)`, running = accent, neutral gray
- **Chips** render status at low opacity over the ground (`--chip-*-bg` ~12–14%) — color-coded, never color-only (chips pair color + label)

## Typography

System stacks only. Display faces are retired.

- **UI:** `system-ui, -apple-system, "Segoe UI", Roboto, …`
- **Identifiers, timestamps, counts:** `ui-monospace, "SF Mono", "Cascadia Mono", …` — every CR name, hash, and time is mono; attempt names render short (`workflow · hash8`), full names live one click away
- **Scale:** 0.72 / 0.8 / 0.85 / 0.9 / 1.05 / 1.25 rem; table body 0.8rem; page titles 1.25rem at weight 650

## Components

- **`.tbl`** — the primary object. Dense table: sticky uppercase micro-headers, 32px rows, hairline row borders, hover highlight, right-aligned tabular-numeric time/count columns, `.is-failed` row tint. Sub-rows (`.subrow`) render hidden and expand per-group via the chevron cell.
- **`.chip`** — status vocabulary shared by every view: `failed`, `in flight`, `reconciling`, `queued`, `armed`, `dispatch lost`, `verdict`, `validated`, `superseded`. One chip component, dot + label, soft background.
- **`.tabs` / `.seg`** — filter tabs (state) and window segmented control (24h · 7d · all), always with counts; the tab counts ARE the window summary.
- **`.alertline`** — aggregated recurring failures (e.g. multiple dispatch losses) as one actionable banner with an SVG marker. Repetition is collapsed, never repeated as rows.
- **Sidebar** — slim 190px, mono logo, icon+label links, active state = inset accent bar + tint, count badges where useful.
- **Empty states** — dashed-border card, one sentence, one next action.

## Layout

`app-layout` flex: 190px sidebar + fluid main (max 1400px, 1rem/1.5rem padding). Page header: title left, identity + theme toggle right. Below 900px the sidebar becomes a top bar and tables scroll horizontally inside their wrap.

## Principles

1. **The table is the product.** Every list is a real table with column headers — no text walls, ever.
2. **Failed first.** Failures rank above in-flight work, which ranks above outcomes and history, on every list.
3. **Humans read labels, machines read hashes.** Subjects render as PR numbers/targets; hashes and full CR names are drill-down.
4. **Repetition is a defect.** Identical rows collapse into counts; recurring failures collapse into one alert.
5. **Status color is the only decoration.** One blue accent for interactivity; every other hue is semantic.
6. **k8s-native density.** Console rows, tabular numerals, relative time. Density is respect — but it is *organized* density.

## Third-party Assets & the Workflow Code Island

The console runs **no JavaScript build step** in development or CI: all
third-party code is vendored as prebuilt artifacts under
`internal/ui/static/` (htmx, Alpine, fonts) — a commit *is* the artifact.

The **Workflow Code island** (Monaco + monaco-yaml, ADR-0012 §2, #416) is
the one conscious amendment: no npm release of monaco-yaml ships UMD, so the
island ships as **one committed esbuild bundle**
(`internal/ui/static/vendor/code-island/`: `code-island.js`, the two workers,
`code-island.css`, `codicon.ttf` — ~3.7 MB total, a bounded cost the ADR
priced in). The build environment is pinned and reproducible in
`tools/code-island/` (`npm ci && npm run build` there regenerates the
artifact on version bumps); nothing in `make`, CI, or the dev loop invokes
it. The bundle exports only `HarmostesCodeIsland.mount(opts) → handle` —
all console logic (schema fetch, oklch→hex theme mapping from tokens.css,
`window.harmostesCodeIsland` handle) stays in hand-written,
unbundled `static/js/code-island-glue.js`.

Island visual rules: colors come exclusively from `tokens.css`, read live
via computed styles (the theme toggle re-maps without reload — no color
literals in the island); monospace per the identifier rule; no minimap. Editing
is live (ADR-0012 2026-12-16: cluster-native Save = CR write; repo-delivered
renders read-only with the MR-bridge propose as the escape hatch);
validation markers and schema completion come from `/api/schema`, never a
hand-written schema.

## Run-Detail Structure (#547)

The detail page groups into four zones — **masthead** (identity header + a
`ds-facts` grid absorbing claim/objective), **watch** (execution graph +
waterfall, the operator's first question), **read** (Workflow Code |
Event Timeline, the #533 duo, now below the watch), **ledger** (runs, node
results, evidence — `.tbl` tables, not stacked dl/card rows: the table is
the product). The `ds-section` family finally carries its styles: bordered
panels on `--bg-alt`, `sp-5` rhythm between zones, `sp-4/sp-2` around
headings (more space above than below). No tabs — density over whitespace
means everything visible in minimum scroll. Below 900px the sidebar topbar
wraps (it used to push the page 141px wide at phone widths).

## data-testid Registry (ADR-0012 §6, #421)

Every island and dynamic fragment the tests hook carries a `data-testid`.
**The template is the source of truth**: renaming or removing a hook here is
a code change that must update the specs (and this registry) in the same PR
— never a style tweak. New hooks get added here when they ship. The E2E
specs share helpers (`e2e/tests/helpers.ts`) so wait policy and identity
headers change in one place; `data-island-state="ready"` plus the
`window.harmostesCodeIsland` handle are the island's two additional hooks.

| Hook | Template | Hooked by |
| --- | --- | --- |
| `workflow-code-pane`, `event-timeline-pane` (first-render, no tab), `run-graph-section`, `code-island` (mounts here too) | `pages/attempt_detail.html` | event-timeline, code-island, run-detail specs |
| `run-link`, `subject-cell`, `tab-*` (all/failed/inflight/verdicts) | `pages/attempts.html` | runs spec |
| `wf-controls`, `wf-trigger`, `wf-enable`, `wf-disable`, `wf-delete` | `pages/detail.html` | lifecycle spec |
| `event-timeline`, `event-timeline-empty`, `timeline-row`, `timeline-row-{kind,time,details,payload}` | `pages/frag_event_timeline.html` | event-timeline specs |
| `graph-node`, `timing-lane` | `pages/frag_run_graph.html` | run-detail, live-event specs |
| `topology`, `topology-node`, `topology-edge` | `pages/frag_topology.html` | topology, inspector specs |
| `wall-card`, `wall-card-title`, `wall-alert` | `pages/frag_wall.html` | wall spec |
| `wall-current`, `wall-counts`, `wall-live-tokens` | `pages/frag_wall.html` | wall live specs (#594: Now column + header state tally; #604: live token stream) |
| `wall-hold`, `wall-tokens-none` | `pages/frag_wall.html` | the parked claim's why + the honest empty token cell (queued rows carry no usage of their own; the workflow-cache fallback that painted one session's numbers onto every row is gone) |
| `code-island`, `inspector`, `inspector-field`, `inspector-apply`, `inspector-status`, `propose-button`, `propose-link`, `propose-panel`, `propose-source`, `propose-status`, `conflict-panel`, `conflict-heading`, `conflict-files`, `conflict-file`, `conflict-diff`, `conflict-diff-line`, `conflict-reapply`, `conflict-force`, `conflict-status`, `rev-historical`, `revisions-link`, `rev-switch`, `rev-switch-option`, `revert-panel`, `revert-button`, `revert-status`, `doc-undo`, `undo-button`, `redo-button` | `pages/template_detail.html` (+ shared `static/js/document-undo.js`) | code-island, inspector, propose specs; source-conflict spec (#1113: conflict panel skeleton + diff lines + Re-apply/Force, filled by the propose JS); revision-revert spec (#1114: revert panel on historical cluster-native revisions); document-undo spec (#1114: undo/redo buttons on every authorable detail page) |
| `provenance-chip`, `save-panel`, `save-button`, `save-status`, `code-island-editable`, `test-panel`, `test-run`, `test-status`, `test-link`, `test-error`, `export-panel`, `export-button`, `export-status`, `export-link`, `export-source` | `pages/template_detail.html` (+ shared `static/js/template-test-glue.js`) | template-save, template-new flow specs (#1111: the derived provenance class + the cluster-native save path; #1112: the cluster-native Save / Test / Export affordance split — `test-*` reuse the authoring page's loop hooks through the shared glue; repo-delivered keeps `propose-panel` as the escape hatch and never renders Test/Export) |
| `view-toggle`, `view-toggle-code`, `view-toggle-canvas`, `canvas-island`, `canvas-empty` | `pages/template_detail.html` | canvas spec (#1077 slice 2: canvas⇄code toggle, dagre projection mount, honest empty state) |
| `payload-section`, `payload-root`, `payload-file`, `payload-content`, `payload-absent` | `pages/template_detail.html`, `source_files.go` fragments | payload-drawer component tests (#1077 slice 3b: repo task text + plugin scripts read-only, htmx once-expand, absent-source posture) |
| `new-name`, `new-name-status`, `new-description`, `canvas-island-new`, `palette`, `palette-vocabulary`, `palette-prepare-plugin`, `palette-agent-plugin`, `palette-deploy-plugin`, `agent-toggle`, `inspector-new`, `inspector-new-empty`, `inspector-new-node`, `inspector-new-form`, `inspector-new-fields`, `test-loop`, `test-run`, `test-status`, `test-link`, `test-error`, `create-panel`, `create-button`, `create-status`, `doc-undo`, `undo-button`, `redo-button` | `pages/template_new.html` (+ shared `static/js/template-test-glue.js`, `static/js/document-undo.js`) | template-new spec, template-new component tests (#1087 slice 5b: new-file authoring page — editable island, palette mutations, in-page inspector focus, throwaway-CR test loop; #1112: cluster-native create gate replacing the retired propose-new shortcut (`create-panel` always renders; the panel names the export target when a document-mode source is configured); #1114: document undo/redo stack; `view-toggle-code/-canvas` + `code-island` reuse the detail-page conventions) |
| `inspector-form` | `pages/template_detail.html` | canvas, inspector specs (the inspector's form hook — unregistered until now, added with #1087 slice 5b) |
| `canvas-diagnostics` | `pages/template_detail.html` + `canvas-glue.js` | canvas spec (slice 4: schema-verdict chip re-read from the island's markers(); unregistered until now, added with #1087 slice 5b) |
| `rev-option`, `rev-picker`, `rev-graph-diff`, `revisions-empty`, `topology-pane`, `topology-legend`, `yaml-diff`, `yaml-diff-line` | `pages/template_revisions.html` | topology diff assertions |
| `tpl-table`, `tpl-row-link`, `tpl-new-workflow`, `tpl-new-template`, `tpl-provenance`, `graph-canvas` | `pages/templates.html`, `frag_run_graph.html`, `frag_topology.html` | workflows spec, template-new spec (library table + CTAs; `tpl-new-template` is the #1087 slice 5b authoring CTA, mayWrite-gated), template-save spec (#1111: `tpl-provenance` derives the authoring class per row), run-detail/topology (canvas) |
| `trigger-edge`, `[data-node="trigger"]` | `frag_run_graph.html`, `frag_topology.html` | runs/topology specs (the virtual trigger node + its dashed cause-edge, #541) |
| `fact-grid`, `runs-table`, `noderes-table`, `evidence-table` | `pages/attempt_detail.html` | run-detail specs (#547: masthead facts + ledger as tables) |
| `runlogs-drawer`, `runlogs-lines` | `pages/frag_run_logs.html` + `_lines` | log-drawer specs (#551: full-width below the runs table, NEWEST FIRST, poll swaps only the lines element) |
| `wall-section`, `wall-workflow-cell`, `wall-workflow-link`, `wall-steps`, `wall-more` | `pages/frag_wall.html` | wall specs (#554: template → workflow → subject sections; strips reuse `rg-state-*` paint) |
| `wf-new-{link,form,name,cadence,template,templates,submit}` | `pages/workflow_new.html`, `pages/workflows.html` | workflows spec |
| `knowledge-scope-table`, `knowledge-scope-row-{name}`, `knowledge-scope-name` | `pages/knowledge.html` | knowledge specs (KS-4: scopes table, name cell links the dossier list) |
| `knowledge-entity-table`, `knowledge-entity-id` | `pages/knowledge_scope.html` | knowledge specs (KS-4: entity list; the id cell links the dossier) |
| `knowledge-dossier`, `knowledge-record-banner`, `knowledge-fact-table`, `knowledge-relation-out-table`, `knowledge-relation-in-table` | `pages/knowledge_entity.html` | knowledge specs (KS-4: dossier — banner per adjudicated predicate, facts with every lifecycle status, relations both ways) |
| `knowledge-conflict-table` | `pages/knowledge_conflicts.html` | knowledge specs (KS-4: the queue — exactly the store's unresolved ties, read-only, KS-8 resolves) |
| `arch-repo-table`, `arch-repo-row-{scope}`, `arch-scope-name`, `arch-repo-stamp`, `arch-repo-unstamped`, `arch-repo-unavailable` | `pages/architecture.html` | item 9 #1076 (landing — one row per ingested revision; the identity stamp displayed, never verified against a claim the page doesn't make) |
| `arch-scope-title`, `arch-scope-repo`, `arch-scope-revision`, `arch-census-table`, `arch-census-row-{kind}`, `arch-edge-census-table`, `arch-edge-census-row-{kind}`, `arch-edge-census-row-unresolved`, `arch-routes-table`, `arch-route-row`, `arch-routes-empty`, `arch-routes-truncated`, `arch-search-form`, `arch-search-input`, `arch-search-submit`, `arch-entity-table`, `arch-entity-row`, `arch-search-empty`, `arch-search-error` | `pages/architecture_scope.html` | item 9 #1076 (one code graph — kind census (two tables, never row-paired), the matched-route map, entity search linking the knowledge dossier; the rig coverage warning carried onto the miss state) |
| `arch-staleness-chip`, `arch-staleness-latest`, `arch-staleness-stale`, `arch-staleness-state` | `pages/architecture.html`, `pages/architecture_scope.html` | #1138 (freshness chip — served vs latest ingested + age + watching-workflow state; the degrade branch stays on `arch-repo-unavailable`) |
| `arch-path-form`, `arch-path-from`, `arch-path-to`, `arch-path-submit` | `pages/architecture_scope.html`, `pages/knowledge_entity.html`, `pages/architecture_path.html` | #1138 (the path entry points: scope page, entity dossier (from pre-filled), path page re-run) |
| `arch-path-title`, `arch-path-steps`, `arch-path-step`, `arch-path-empty`, `arch-path-note` | `pages/architecture_path.html` | #1138 (the ordered step list of a directed path, or the honest no-path state carrying the ops note naming the kinds searched) |
| `data-island-state` (attribute), `window.harmostesCodeIsland` (JS handle) | island glue | code-island, inspector, propose specs |
