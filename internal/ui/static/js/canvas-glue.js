// Template Canvas glue (ADR-0012 canvas amendment, #1077 slice 2) — the
// application's hand-written half of the canvas island, mirroring the
// code-island split (#416): the vendored bundle
// (static/vendor/canvas-island/canvas-island.js) is pure third-party
// (@xyflow/react, dagre, React, the YAML parser); everything the console
// itself decides lives here — projecting the canonical Document into
// nodes/edges, mapping tokens.css onto the canvas theme, the canvas⇄code
// toggle, and the refresh hook that keeps the projection in step when the
// inspector patches the document.
//
// The canvas is a PROJECTION. It never holds authoritative state
// (windmill's rule); the Document the code island holds is the one truth,
// and every save path (inspector apply, MR bridge) goes through it.
(function () {
	'use strict'

	function cssVar(name) {
		return getComputedStyle(document.documentElement).getPropertyValue(name).trim()
	}

	// Palette derived live from tokens.css — same contract as the code
	// island's theme mapping: read the tokens, never rename them. The
	// canvas consumes them as CSS custom properties (--xy-*), so unlike
	// Monaco no oklch conversion is needed; the vars are set on the mount
	// element and a class observer re-applies them on theme flips.
	function applyTheme(el) {
		var vars = {
			'--xy-background-color': cssVar('--bg'),
			'--xy-node-background-color': cssVar('--bg-alt'),
			'--xy-node-color': cssVar('--ink'),
			'--xy-node-border': '1px solid ' + cssVar('--border'),
			'--xy-edge-stroke': cssVar('--border'),
			'--xy-edge-stroke-width': '1.5',
			'--xy-handle-background-color': cssVar('--bg-alt'),
			'--xy-handle-border-color': cssVar('--border'),
		}
		Object.keys(vars).forEach(function (k) { el.style.setProperty(k, vars[k]) })
	}

	// basename cuts a path for display — "​/skills/pr-review/SKILL.md"
	// renders as pr-review/SKILL.md's tail; model ids are shown EXACT
	// (#502: ids are exact, never truncated into ghosts).
	function basename(p) {
		if (!p) return ''
		var parts = String(p).split('/')
		return parts[parts.length - 1]
	}

	function firstStr(v) {
		return v === undefined || v === null ? '' : String(v)
	}

	// pluginFacts renders a plugin ref as card rows: name is load-bearing,
	// image/configMap/args/timeout qualify it. Absent keys produce no row
	// (honest empty — no dash-padding).
	function pluginFacts(spec, indent) {
		var p = spec && spec.plugin
		if (!p || typeof p !== 'object') return []
		var rows = [['plugin', firstStr(p.name)]]
		if (p.image) rows.push(['image', firstStr(p.image)])
		if (p.configMap) rows.push(['configMap', firstStr(p.configMap)])
		if (p.timeout) rows.push(['timeout', firstStr(p.timeout)])
		return rows
	}

	// projectDocument — the ONE document→graph function. The WorkflowTemplate
	// spec's shape is the pipeline (ADR-0001): prepare → agent → deploy,
	// with the gate riding the agent's config (the compiled graph has no
	// separate gate node — arc-4 language). Nodes appear only for fields
	// the document actually carries; the trigger is a WORKFLOW surface and
	// never renders on a template view (no Source-projection asymmetry).
	function projectDocument(text) {
		var doc = window.HarmostesCanvasIsland.parseYAML(text)
		var spec = (doc && doc.spec) || {}
		var nodes = []
		var edges = []
		var prev = null

		function agentRows(a) {
			var rows = []
			if (a.model) rows.push(['model', firstStr(a.model)])
			if (a.skill) rows.push(['skill', basename(a.skill)])
			if (a.gate && a.gate.plugin && a.gate.plugin.name) rows.push(['gate', firstStr(a.gate.plugin.name)])
			if (a.maxFixes !== undefined && a.maxFixes !== null) rows.push(['maxFixes', firstStr(a.maxFixes)])
			if (a.thinking) rows.push(['thinking', firstStr(a.thinking)])
			if (a.timeout) rows.push(['timeout', firstStr(a.timeout)])
			return rows
		}

		[
			{ id: 'prepare', title: 'Prepare', spec: spec.prepare, kind: 'plugin' },
			{ id: 'agent', title: 'Agent', spec: spec.agent, kind: 'agent' },
			{ id: 'deploy', title: 'Deploy', spec: spec.deploy, kind: 'plugin' },
		].forEach(function (def) {
			if (!def.spec || typeof def.spec !== 'object') return
			var rows = def.kind === 'agent' ? agentRows(def.spec) : pluginFacts(def.spec)
			nodes.push({
				id: def.id,
				type: 'card',
				data: { title: def.title, kind: def.kind, rows: rows },
			})
			if (prev) edges.push({ id: prev + '->' + def.id, source: prev, target: def.id })
			prev = def.id
		})
		return { nodes: nodes, edges: edges }
	}

	function currentProjection() {
		var island = window.harmostesCodeIsland
		if (!island || !island.getText) return null
		return projectDocument(island.getText())
	}

	var state = { mounted: false }

	function mountEl() { return document.getElementById('canvas-island') }

	// ---- Schema diagnostics chip (slice 4) ----
	// The canvas is a projection, so its schema verdict is the code island's
	// markers() re-read — one verdict, two surfaces, never an opinion of its
	// own. markers() LAGS setText (Monaco validates asynchronously), so each
	// refresh arms a short poll (~1.5s: an immediate read plus 300ms ticks);
	// a newer refresh restarts the poll and its newest read wins. No handle
	// (schema still fetching) reads as zero markers — degraded, silent, the
	// island's own contract.
	var DIAG_TICK_MS = 300
	var DIAG_TICKS = 5 // ~1.5s of reads after a setText-driven refresh
	var diagEpoch = 0

	function renderDiagnostics(el) {
		var island = window.harmostesCodeIsland
		var markers = island && island.markers ? island.markers() : []
		var chip = el.querySelector('[data-testid="canvas-diagnostics"]')
		if (!markers || markers.length === 0) {
			if (chip) chip.remove()
			return
		}
		if (!chip) {
			chip = document.createElement('div')
			chip.className = 'canvas-diagnostics'
			chip.setAttribute('data-testid', 'canvas-diagnostics')
			el.appendChild(chip)
		}
		chip.textContent = 'schema: ' + markers.length + ' issue' + (markers.length === 1 ? '' : 's')
		chip.title = markers[0].message ? String(markers[0].message) : 'schema violation'
	}

	function pollDiagnostics() {
		diagEpoch++
		var epoch = diagEpoch
		var ticks = 0
		var timer = null
		function stop() { if (timer !== null) { clearInterval(timer); timer = null } }
		function tick() {
			// A newer poll supersedes this one — stop OUR interval only:
			// the id lives in this poll's closure, never in a shared cell a
			// stale tick could mis-read as the newer poll's (live-learned:
			// a shared diagTimer let poll N's leftover tick clear poll N+1).
			if (epoch !== diagEpoch || ticks >= DIAG_TICKS) { stop(); return }
			var el = mountEl()
			if (!el || !state.mounted) { stop(); return }
			renderDiagnostics(el)
			ticks++
		}
		tick()
		timer = setInterval(tick, DIAG_TICK_MS)
	}

	function renderInto(el, model) {
		if (model.nodes.length === 0) {
			el.setAttribute('data-island-state', 'ready')
			var empty = el.querySelector('[data-testid="canvas-empty"]')
			if (!empty) {
				empty = document.createElement('div')
				empty.className = 'canvas-empty'
				empty.setAttribute('data-testid', 'canvas-empty')
				empty.textContent = 'The document carries no pipeline shape (no prepare / agent / deploy).'
				el.appendChild(empty)
			}
			return
		}
		var empty = el.querySelector('[data-testid="canvas-empty"]')
		if (empty) empty.remove()
		window.HarmostesCanvasIsland.updateCanvas(el, model, {
			onNodeClick: focusInspector,
		})
	}

	function refreshCanvas() {
		var el = mountEl()
		if (!el || !state.mounted) return
		var model = currentProjection()
		if (model) renderInto(el, model)
		pollDiagnostics()
	}

	// Card click = inspector focus: the same node-selection path the
	// topology SVG uses (?node= drives the server-rendered panel; rev
	// carried so the version switcher's selection survives). identity on
	// the card, config behind the click (arc-4 rule).
	function focusInspector(nodeId) {
		var url = new URL(window.location.href)
		url.searchParams.set('node', nodeId)
		window.location.href = url.toString()
	}

	function showView(view) {
		var canvas = mountEl()
		var code = document.getElementById('code-island')
		if (!canvas || !code) return
		var canvasOn = view === 'canvas'
		canvas.hidden = !canvasOn
		code.hidden = canvasOn
		document.querySelectorAll('[data-view-toggle]').forEach(function (b) {
			var on = b.getAttribute('data-view-toggle') === view
			b.setAttribute('aria-pressed', on ? 'true' : 'false')
			b.classList.toggle('view-toggle--on', on)
		})
		if (canvasOn && !state.mounted) {
			state.mounted = true
			applyTheme(canvas)
		}
		if (canvasOn) refreshCanvas()
	}

	document.addEventListener('DOMContentLoaded', function () {
		var canvas = mountEl()
		if (!canvas || !window.HarmostesCanvasIsland) return

		document.querySelectorAll('[data-view-toggle]').forEach(function (b) {
			b.addEventListener('click', function () { showView(b.getAttribute('data-view-toggle')) })
		})

		// The inspector patches the island's document (setText) — the
		// canvas must re-project or it shows a stale graph. The code
		// island's handle materialises ASYNCHRONOUSLY behind a lazy
		// getter (schema fetch), so a direct wrap here would see null —
		// wrap through the getter instead: whichever handle it yields
		// gets its setText wrapped once, memoized on the handle itself.
		var desc = Object.getOwnPropertyDescriptor(window, 'harmostesCodeIsland')
		if (desc && desc.get && desc.configurable) {
			Object.defineProperty(window, 'harmostesCodeIsland', {
				configurable: true,
				get: function () {
					var h = desc.get.call(window)
					if (h && !h.__canvasRefreshWrapped && h.setText) {
						h.__canvasRefreshWrapped = true
						var orig = h.setText
						h.setText = function (text) {
							var r = orig.call(h, text)
							refreshCanvas()
							return r
						}
					}
					return h
				},
			})
		}

		// Theme flips swap the html class; re-map the --xy-* vars so the
		// canvas follows without a re-mount.
		new MutationObserver(function () {
			if (state.mounted) applyTheme(mountEl())
		}).observe(document.documentElement, { attributes: true, attributeFilter: ['class'] })

		// E2E handle — the projection is pure, so tests can assert on the
		// graph shape without scraping SVG internals.
		window.harmostesCanvas = {
			project: function () { return currentProjection() },
			refresh: refreshCanvas,
			show: showView,
		}
	})
})()
