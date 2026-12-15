// New-template authoring glue (#1087 slice 5b) — the page's own half of
// /templates/new. The code island remains the single truth: EVERY control
// here (name, description, palette, inspector) is a document mutation —
// getText → parseYAML → mutate → stringifyYAML → setText — and the canvas
// re-projects off setText, never from local state (the detail page's rule,
// unchanged). No framework, no build step.
//
// The projection itself is NOT re-implemented here: canvas-glue.js runs on
// this page and owns the canonical projectDocument, the code⇄canvas toggle,
// the theme mapping and the diagnostics chip — this page mounts its canvas
// as #canvas-island so all of that activates untouched. The ONE behavioral
// difference lives below (installInPageFocus): canvas-glue's card click
// navigates to ?node=, which would destroy this page's unsaved document;
// this page's clicks must focus the inspector in place.
(function () {
	'use strict'

	// The workflow create route's rule (workflows.go workflowNameRe) — the
	// name must pass here BEFORE it can ride a propose or a test loop.
	var NAME_RE = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/

	function island() { return window.harmostesCodeIsland }

	function byTestID(id) { return document.querySelector('[data-testid="' + id + '"]') }

	function cssVar(name) {
		return getComputedStyle(document.documentElement).getPropertyValue(name).trim()
	}

	function pathGet(obj, path) {
		var parts = path.split('.')
		var cur = obj
		for (var i = 0; i < parts.length; i++) {
			if (!cur || typeof cur !== 'object') return undefined
			cur = cur[parts[i]]
		}
		return cur
	}

	function escapeAttr(v) {
		return String(v).replace(/&/g, '&amp;').replace(/"/g, '&quot;').replace(/</g, '&lt;')
	}

	function readDoc() {
		var h = island()
		if (!h || !h.getText || !window.HarmostesCanvasIsland) return null
		return window.HarmostesCanvasIsland.parseYAML(h.getText())
	}

	// mutateDocument — the ONE write path (see file header). No-op while the
	// editor handle is absent (schema still fetching): honest, silent, the
	// island's own contract.
	function mutateDocument(fn) {
		var h = island()
		if (!h || !h.getText || !window.HarmostesCanvasIsland) return
		var doc = window.HarmostesCanvasIsland.parseYAML(h.getText())
		if (!doc || typeof doc !== 'object') return
		if (!doc.metadata || typeof doc.metadata !== 'object') doc.metadata = {}
		if (!doc.spec || typeof doc.spec !== 'object') doc.spec = {}
		fn(doc)
		h.setText(window.HarmostesCanvasIsland.stringifyYAML(doc))
	}

	// ---- Document→page sync ----
	// The palette and the agent toggle re-read the DOCUMENT (not local
	// state) on every setText — an inspector apply or a hand edit in Monaco
	// must not leave them lying.
	function setPicker(id, value) {
		var el = byTestID(id)
		if (el) el.value = value === undefined || value === null ? '' : String(value)
	}

	function syncFromDoc() {
		var doc = readDoc()
		if (!doc || typeof doc !== 'object') return
		var spec = doc.spec || {}
		setPicker('palette-prepare-plugin', pathGet(spec, 'prepare.plugin.name'))
		setPicker('palette-agent-plugin', pathGet(spec, 'agent.gate.plugin.name'))
		setPicker('palette-deploy-plugin', pathGet(spec, 'deploy.plugin.name'))
		var toggle = byTestID('agent-toggle')
		if (toggle) toggle.checked = !!(spec.agent && typeof spec.agent === 'object')
	}

	// Wrap the island's setText through its lazy getter (canvas-glue's exact
	// pattern, memoized on the handle): every write re-syncs the palette.
	function installSetTextSync() {
		var desc = Object.getOwnPropertyDescriptor(window, 'harmostesCodeIsland')
		if (!desc || !desc.get || !desc.configurable) return
		Object.defineProperty(window, 'harmostesCodeIsland', {
			configurable: true,
			get: function () {
				var h = desc.get.call(window)
				if (h && !h.__newTemplateSync && h.setText) {
					h.__newTemplateSync = true
					var orig = h.setText
					h.setText = function (text) {
						var r = orig.call(h, text)
						syncFromDoc()
						return r
					}
				}
				return h
			},
		})
	}

	// ---- In-page inspector focus (the one override) ----
	// canvas-glue.js calls HarmostesCanvasIsland.updateCanvas(el, model,
	// { onNodeClick: <navigate to ?node=> }) at EVERY refresh; navigating
	// would destroy this page's unsaved document. The vendor namespace's
	// exports are getter-only (cannot assign ns.updateCanvas), but the
	// window BINDING is a plain assignment — so the namespace is swapped
	// for a proxy that intercepts just updateCanvas and swaps the click
	// option before delegation: the canonical projection keeps running
	// while this page's card clicks focus the inspector in place. If the
	// vendor ever freezes the window binding too, the e2e spec's
	// no-navigation assertion breaks loudly — that is the safety net, not
	// silence.
	function installInPageFocus() {
		var ns = window.HarmostesCanvasIsland
		if (!ns || typeof ns.updateCanvas !== 'function' || ns.__newTemplateProxied) return
		var proxied = new Proxy(ns, {
			get: function (target, prop) {
				var v = target[prop]
				if (prop === 'updateCanvas' && typeof v === 'function') {
					return function (el, model, opts) {
						var o = Object.assign({}, opts, { onNodeClick: focusInspector })
						return v.call(target, el, model, o)
					}
				}
				return v
			},
		})
		try {
			window.HarmostesCanvasIsland = proxied
		} catch (e) {
			return // binding read-only: canvas-glue's navigation stands, the e2e tier will say so
		}
	}

	// The inspector's param space per node — mirrors inspect.go's whitelist
	// (lockstep-pinned there by TestInspectFieldsMatchChartCRD); an unknown
	// path is the server's rejection, not this list's drift.
	var INSPECTOR_FIELDS = {
		prepare: [
			{ path: 'prepare.plugin.name', label: 'Plugin', kind: 'string' },
		],
		agent: [
			{ path: 'agent.enabled', label: 'Enabled', kind: 'bool' },
			{ path: 'agent.model', label: 'Model', kind: 'string' },
			{ path: 'agent.skill', label: 'Skill', kind: 'string' },
			{ path: 'agent.gate.plugin.name', label: 'Gate plugin', kind: 'string' },
			{ path: 'agent.maxFixes', label: 'Max fix attempts', kind: 'int' },
		],
		deploy: [
			{ path: 'deploy.plugin.name', label: 'Plugin', kind: 'string' },
		],
	}

	function fieldInput(f, value) {
		if (f.kind === 'bool') {
			// EFFECTIVE value: nil reads as enabled (the compile default).
			var on = value === undefined ? true : value === true
			return '<label class="wf-new-field inspector-field"><span>' + f.label + '</span>' +
				'<input type="checkbox" name="' + f.path + '" data-testid="inspector-field" data-initial="' + (on ? 'true' : 'false') + '"' + (on ? ' checked' : '') + '></label>'
		}
		if (f.kind === 'int') {
			var v = value === undefined || value === null || value === '' ? '' : String(value)
			return '<label class="wf-new-field inspector-field"><span>' + f.label + '</span>' +
				'<input type="number" step="1" min="0" name="' + f.path + '" data-testid="inspector-field" data-initial="' + escapeAttr(v) + '" value="' + escapeAttr(v) + '"></label>'
		}
		return '<label class="wf-new-field inspector-field"><span>' + f.label + '</span>' +
			'<input type="text" name="' + f.path + '" data-testid="inspector-field" data-initial="' + escapeAttr(value === undefined ? '' : value) + '" value="' + escapeAttr(value === undefined ? '' : value) + '"></label>'
	}

	function focusInspector(nodeId) {
		var section = byTestID('inspector-new')
		var form = document.getElementById('inspector-new-form')
		var empty = byTestID('inspector-new-empty')
		var chip = byTestID('inspector-new-node')
		var holder = byTestID('inspector-new-fields')
		var status = byTestID('inspector-status')
		var fields = INSPECTOR_FIELDS[nodeId]
		if (!section || !form || !holder || !fields) return
		var doc = readDoc()
		var spec = (doc && doc.spec) || {}
		var html = ''
		fields.forEach(function (f) { html += fieldInput(f, pathGet(spec, f.path)) })
		holder.innerHTML = html
		form.hidden = false
		if (empty) empty.hidden = true
		if (chip) chip.textContent = nodeId
		form.setAttribute('data-node', nodeId)
		if (status) status.textContent = ''
		section.scrollIntoView({ behavior: 'smooth', block: 'start' })
		// One accent flash — read from tokens.css, set inline (the canvas
		// glue's contract: read the tokens, never rename them), removed so
		// the highlight states a click, not a condition.
		section.style.outline = '1px solid ' + (cssVar('--accent') || 'currentColor')
		setTimeout(function () { section.style.outline = '' }, 1200)
	}

	function wireInspectorApply() {
		var form = document.getElementById('inspector-new-form')
		if (!form) return
		form.addEventListener('submit', function (e) {
			e.preventDefault()
			var h = island()
			var status = byTestID('inspector-status')
			function say(msg) { if (status) status.textContent = msg }
			if (!h || !h.getText) { say('editor not ready'); return }
			var edits = []
			form.querySelectorAll('[data-testid="inspector-field"]').forEach(function (input) {
				var initial = input.getAttribute('data-initial') || ''
				var now, value
				if (input.type === 'checkbox') {
					now = input.checked ? 'true' : 'false'
					value = input.checked
				} else if (input.type === 'number') {
					now = input.value
					value = input.value === '' ? 0 : Number(input.value)
				} else {
					now = input.value
					value = input.value
				}
				if (now !== initial) edits.push({ path: input.name, value: value })
			})
			if (edits.length === 0) { say('no changes'); return }
			fetch('/api/inspect', {
				method: 'POST',
				headers: { 'Content-Type': 'application/json' },
				body: JSON.stringify({ document: h.getText(), edits: edits }),
			}).then(function (resp) {
				return resp.text().then(function (text) {
					if (!resp.ok) { say('rejected: ' + text); return }
					var out = JSON.parse(text)
					h.setText(out.document)
					form.querySelectorAll('[data-testid="inspector-field"]').forEach(function (input) {
						input.setAttribute('data-initial', input.type === 'checkbox' ? (input.checked ? 'true' : 'false') : input.value)
					})
					say('applied ' + edits.length + ' change' + (edits.length > 1 ? 's' : '') + ' to the document')
				})
			}).catch(function (err) { say('failed: ' + err) })
		})
	}

	// ---- Identity: name / description drive the document ----
	function validName(name) {
		return name !== '' && name.length <= 63 && NAME_RE.test(name)
	}

	function wireIdentity() {
		var nameEl = byTestID('new-name')
		var descEl = byTestID('new-description')
		var status = byTestID('new-name-status')
		function say(msg) { if (status) status.textContent = msg }
		if (nameEl) {
			nameEl.addEventListener('input', function () {
				var v = nameEl.value.trim()
				var ok = v === '' || validName(v) // empty = not yet named, not an error
				say(ok ? '' : 'invalid template name — lowercase alphanumeric and hyphens, max 63')
				// An invalid name clears metadata.name: a broken name can
				// never ride a propose or a test run (the schema may not
				// flag it — the gate here is the honest wall).
				mutateDocument(function (doc) { doc.metadata.name = ok ? v : '' })
			})
		}
		if (descEl) {
			descEl.addEventListener('input', function () {
				mutateDocument(function (doc) { doc.spec.description = descEl.value })
			})
		}
	}

	// ---- Stage palette ----
	// The pickers render as free-text inputs (the honest fallback); when the
	// server embedded a vocabulary, the glue upgrades each to a select —
	// one control shape server-side, two data realities.
	function upgradePickers() {
		var vocab = []
		var el = byTestID('palette-vocabulary')
		try { vocab = JSON.parse(el ? el.textContent : '[]') || [] } catch (e) { vocab = [] }
		if (!vocab.length) return
		;['palette-prepare-plugin', 'palette-agent-plugin', 'palette-deploy-plugin'].forEach(function (id) {
			var input = byTestID(id)
			if (!input || input.tagName !== 'INPUT') return
			var sel = document.createElement('select')
			sel.setAttribute('data-testid', id)
			sel.className = input.className
			var blank = document.createElement('option')
			blank.value = ''
			blank.textContent = '— choose —'
			sel.appendChild(blank)
			vocab.forEach(function (name) {
				var o = document.createElement('option')
				o.value = name
				o.textContent = name
				sel.appendChild(o)
			})
			input.replaceWith(sel)
		})
	}

	var PALETTE_PATHS = {
		'palette-prepare-plugin': 'prepare.plugin.name',
		'palette-agent-plugin': 'agent.gate.plugin.name',
		'palette-deploy-plugin': 'deploy.plugin.name',
	}

	function wirePalette() {
		Object.keys(PALETTE_PATHS).forEach(function (id) {
			var el = byTestID(id)
			if (!el) return
			el.addEventListener('change', function () {
				var path = PALETTE_PATHS[id].split('.')
				mutateDocument(function (doc) {
					// Ensure the intermediate objects exist, then write the
					// leaf — creating the stage block if the document does
					// not carry it yet.
					var cur = doc.spec
					for (var i = 0; i < path.length - 1; i++) {
						if (!cur[path[i]] || typeof cur[path[i]] !== 'object') cur[path[i]] = {}
						cur = cur[path[i]]
					}
					cur[path[path.length - 1]] = el.value
				})
			})
		})
	}

	// Agent toggle: ON/OFF adds/removes the agent stage node (the projection
	// renders what the document carries — enabled:false would still project
	// a card). The removed spec is remembered in memory and restored verbatim
	// on re-enable; a page reload forgets it (the island is the only truth
	// that survives).
	var rememberedAgent = null
	function wireAgentToggle() {
		var toggle = byTestID('agent-toggle')
		if (!toggle) return
		toggle.addEventListener('change', function () {
			mutateDocument(function (doc) {
				if (!toggle.checked) {
					if (doc.spec.agent && typeof doc.spec.agent === 'object') rememberedAgent = doc.spec.agent
					delete doc.spec.agent
				} else {
					doc.spec.agent = rememberedAgent || { model: '', gate: { plugin: { name: 'noop' } } }
				}
			})
			syncFromDoc()
		})
	}

	// ---- Test loop (#1087 canvas throwaway CR) ----
	// POST /workflows (specShape, no templateRef — mutually exclusive by the
	// handler's contract) creates the CR DISABLED and canvas-test-labelled;
	// the lifecycle verbs arm and trigger it. The response to a successful
	// create is a 303 to the new workflow's page — fetch follows it, so
	// success reads as resp.ok.
	function postForm(url, fields) {
		var body = new URLSearchParams()
		Object.keys(fields).forEach(function (k) { body.set(k, fields[k]) })
		return fetch(url, {
			method: 'POST',
			headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
			body: body.toString(),
		})
	}

	// Error pages are HTML; keep the first line so the status stays one line.
	function shortText(t) {
		return String(t).replace(/<[^>]*>/g, ' ').replace(/\s+/g, ' ').trim().slice(0, 200)
	}

	function wireTestLoop() {
		var button = byTestID('test-run')
		var status = byTestID('test-status')
		var error = byTestID('test-error')
		var link = byTestID('test-link')
		if (!button) return
		function sayStatus(m) { if (status) status.textContent = m }
		function sayError(m) { if (error) error.textContent = m }
		// Naming: ALWAYS prefix test- (truncated to the 63-char CR limit).
		// The prefix is what makes the throwaway recognizable in lists and
		// safe to delete in bulk later — even when the template name itself
		// already fits workflowNameRe.
		button.addEventListener('click', function () {
			sayError('')
			if (link) link.hidden = true
			var doc = readDoc()
			var name = doc && doc.metadata ? String(doc.metadata.name || '') : ''
			if (!validName(name)) {
				sayError('a valid template name is required before testing — fix the name field first')
				return
			}
			var wfName = ('test-' + name).slice(0, 63)
			var spec = (doc && doc.spec) || {}
			var shape = JSON.stringify({
				prepare: spec.prepare || {},
				agent: spec.agent || {},
				deploy: spec.deploy || {},
			})
			button.disabled = true
			sayStatus('creating…')
			postForm('/workflows', { name: wfName, specShape: shape, sourceKind: 'schedule' })
				.then(function (resp) {
					if (!resp.ok) return resp.text().then(function (t) { throw new Error(shortText(t)) })
					sayStatus('created (paused) — arming…')
					return postForm('/workflows/' + encodeURIComponent(wfName) + '/enable', {})
				})
				.then(function (resp) {
					if (!resp.ok) return resp.text().then(function (t) { throw new Error(shortText(t)) })
					sayStatus('armed — triggering…')
					return postForm('/workflows/' + encodeURIComponent(wfName) + '/trigger', {})
				})
				.then(function (resp) {
					button.disabled = false
					if (!resp.ok) return resp.text().then(function (t) { throw new Error(shortText(t)) })
					sayStatus('triggered — watch the run')
					if (link) {
						link.href = '/workflows/' + encodeURIComponent(wfName)
						link.textContent = wfName + ' →'
						link.hidden = false
					}
				})
				.catch(function (err) {
					button.disabled = false
					sayStatus('')
					sayError('failed: ' + err.message)
				})
		})
	}

	// ---- Propose (#420 bridge, /templates/new/propose) ----
	function wirePropose() {
		var button = byTestID('propose-new-button')
		if (!button) return
		var status = byTestID('propose-new-status')
		var link = byTestID('propose-new-link')
		function say(msg) { if (status) status.textContent = msg }
		button.addEventListener('click', function () {
			var h = island()
			if (!h || !h.getText) { say('editor not ready'); return }
			var doc = readDoc()
			var name = doc && doc.metadata ? String(doc.metadata.name || '') : ''
			if (!validName(name)) { say('a valid template name is required — fix the name field, then propose'); return }
			// Schema gate (slice 4's rule, same as the detail page): the
			// server compiles the spec itself, so an invalid document can
			// only waste a round-trip — refuse it here with the island's
			// own verdict.
			var markers = h.markers ? h.markers() : []
			if (markers.length > 0) {
				say('refused: schema invalid — ' + markers.length + ' issue' + (markers.length === 1 ? '' : 's') + ' in the Workflow Code; fix the document, then propose again')
				return
			}
			button.disabled = true
			say('proposing…')
			fetch('/templates/new/propose', {
				method: 'POST',
				headers: { 'Content-Type': 'application/json' },
				body: JSON.stringify({ document: h.getText(), payloadFiles: [] }),
			}).then(function (resp) {
				return resp.text().then(function (text) {
					button.disabled = false
					if (!resp.ok) { say('rejected (' + resp.status + '): ' + shortText(text)); return }
					var out = JSON.parse(text)
					say('merge request opened on branch ' + out.branch)
					if (link) {
						link.href = out.url
						link.textContent = 'open the merge request →'
						link.target = '_blank'
						link.rel = 'noopener'
						link.hidden = false
					}
				})
			}).catch(function (err) { button.disabled = false; say('failed: ' + err) })
		})
	}

	// The island handle materialises asynchronously (schema fetch); poll for
	// it briefly to run the first palette sync off the skeleton document.
	function waitAndSync(tries) {
		if (island() && island().getText) { syncFromDoc(); return }
		if (tries <= 0) return
		setTimeout(function () { waitAndSync(tries - 1) }, 100)
	}

	document.addEventListener('DOMContentLoaded', function () {
		installInPageFocus()
		installSetTextSync()
		upgradePickers()
		wireIdentity()
		wirePalette()
		wireAgentToggle()
		wireInspectorApply()
		wireTestLoop()
		wirePropose()
		waitAndSync(80) // ~8s — the schema fetch's own ceiling
	})

	// E2E handle: the projection is canvas-glue's (window.harmostesCanvas is
	// not re-exposed here); this page's own seams are the sync and the focus.
	window.harmostesNewTemplate = {
		sync: syncFromDoc,
		focus: focusInspector,
	}
})()
