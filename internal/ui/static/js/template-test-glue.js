// Template test-loop glue — shared by the new-template authoring page and
// the cluster-native template detail page (#1087 slice 5b test loop, #1112
// editing arc). Creates a throwaway workflow test-<name> from the CURRENT
// document in the code island (POST /workflows specShape — created
// disabled and canvas-test-labelled), arms it, triggers it once, and links
// the run. NO auto-delete: removal is one POST on the workflow's detail
// page. The island stays the single truth — the loop reads its document
// (whatever the author has edited, saved or not).
(function () {
	'use strict'

	// The workflow create route's rule (workflows.go workflowNameRe) — the
	// name must pass here BEFORE the loop can create anything.
	var NAME_RE = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/

	function island() { return window.harmostesCodeIsland }

	function byTestID(id) { return document.querySelector('[data-testid="' + id + '"]') }

	function readDoc() {
		var h = island()
		if (!h || !h.getText || !window.HarmostesCanvasIsland) return null
		return window.HarmostesCanvasIsland.parseYAML(h.getText())
	}

	function validName(name) {
		return name !== '' && name.length <= 63 && NAME_RE.test(name)
	}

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

	document.addEventListener('DOMContentLoaded', wireTestLoop)
})()
