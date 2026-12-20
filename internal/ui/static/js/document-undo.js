// Document undo stack (editing arc #1114, ADR-0012 amendments 2026-12-16):
// a page-lifetime snapshot stack over the Document TEXT on the authoring
// pages (/templates/new, cluster-native template detail). It records every
// change through the code island's onChange hook — typing in Monaco AND
// programmatic setText from the inspector, stage palette, identity fields —
// coalesces consecutive mutations inside ~500ms into ONE undo step, caps the
// history at ~50 entries, clears the redo stack on any new edit, and clears
// the whole stack on a successful save/propose. Undo affects the Document
// ONLY: cluster state is never touched (a throwaway test CR stays).
//
// Two surfaces:
//   window.HarmostesDocumentUndo.create(opts) — the pure controller
//     (record/undo/redo/clear + canUndo/canRedo/size); opts accepts
//     limit/coalesceMs/now so the stack is unit-testable with a fake clock.
//   window.HarmostesDocumentUndo.install(opts) — wires a controller to the
//     asynchronously-materialising code-island handle + the undo/redo
//     buttons (the handle appears after the schema fetch; poll briefly).
(function () {
	'use strict'

	var DEFAULT_LIMIT = 50
	var DEFAULT_COALESCE_MS = 500

	// create returns the snapshot controller over the Document text.
	//
	// past holds the snapshots to undo TO; future the redo snapshots.
	// record(T) is called AFTER the document became T: the pre-change text
	// is pushed onto past unless this mutation coalesces with the previous
	// one (same ~500ms burst — the burst's first snapshot stays at the top,
	// so a burst of typing undoes as one step).
	function create(opts) {
		opts = opts || {}
		var limit = opts.limit > 0 ? opts.limit : DEFAULT_LIMIT
		var coalesceMs = typeof opts.coalesceMs === 'number' ? opts.coalesceMs : DEFAULT_COALESCE_MS
		var clock = typeof opts.now === 'function' ? opts.now : function () { return Date.now() }
		var current = ''
		var past = []
		var future = []
		var lastAt = -Infinity

		function record(text) {
			if (text === current) return false
			var t = clock()
			var coalesce = past.length > 0 && (t - lastAt) < coalesceMs
			if (!coalesce) past.push(current)
			if (past.length > limit) past.splice(0, past.length - limit)
			current = text
			future = [] // a new edit clears the redo stack
			lastAt = t
			return true
		}
		function undo() {
			if (!past.length) return null
			future.push(current)
			current = past.pop()
			lastAt = -Infinity // the next edit after an undo is its own step
			return current
		}
		function redo() {
			if (!future.length) return null
			past.push(current)
			if (past.length > limit) past.splice(0, past.length - limit)
			current = future.pop()
			lastAt = -Infinity
			return current
		}
		// clear empties both stacks (a successful save/propose, or a fresh
		// baseline); an explicit text becomes the new baseline.
		function clear(text) {
			if (typeof text === 'string') current = text
			past = []
			future = []
			lastAt = -Infinity
		}
		return {
			record: record,
			undo: undo,
			redo: redo,
			clear: clear,
			canUndo: function () { return past.length > 0 },
			canRedo: function () { return future.length > 0 },
			size: function () { return past.length },
			futureSize: function () { return future.length },
			limit: limit,
			currentText: function () { return current },
		}
	}

	// install wires a controller to one island handle + its buttons.
	function install(opts) {
		opts = opts || {}
		var undoBtn = opts.undoButton || null
		var redoBtn = opts.redoButton || null
		var controller = create(opts.controller || {})
		var handle = null
		var applying = false
		var ready = false

		function refresh() {
			if (undoBtn) undoBtn.disabled = !controller.canUndo()
			if (redoBtn) redoBtn.disabled = !controller.canRedo()
		}

		// applyText sets the island's document to an undo/redo snapshot. The
		// applying guard keeps the island's own onChange from recording the
		// undo result as a brand-new edit; the canvas still re-projects
		// because setText itself fires its refresh hook.
		function applyText(text) {
			if (text === null || text === undefined || !handle) return
			applying = true
			try {
				handle.setText(text)
			} finally {
				applying = false
			}
			refresh()
		}

		function wire() {
			var h = typeof opts.handle === 'function' ? opts.handle() : null
			if (!h || !h.getText || !h.setText) return false
			handle = h
			controller.clear(h.getText())
			var prev = h.onChange
			h.onChange = function (text) {
				if (!applying) {
					controller.record(text)
					refresh()
				}
				if (typeof prev === 'function') prev(text)
			}
			ready = true
			refresh()
			return true
		}

		if (undoBtn) undoBtn.addEventListener('click', function () { applyText(controller.undo()) })
		if (redoBtn) redoBtn.addEventListener('click', function () { applyText(controller.redo()) })

		// The handle materialises asynchronously (schema fetch); poll for it
		// briefly — ~8s, the same ceiling the page syncs use.
		var tries = 80
		;(function wait() {
			if (wire()) return
			if (--tries <= 0) { refresh(); return }
			setTimeout(wait, 100)
		})()

		return {
			controller: controller,
			ready: function () { return ready },
			undo: function () { applyText(controller.undo()) },
			redo: function () { applyText(controller.redo()) },
			clear: function () { controller.clear(); refresh() },
			canUndo: function () { return controller.canUndo() },
			canRedo: function () { return controller.canRedo() },
		}
	}

	window.HarmostesDocumentUndo = { create: create, install: install }
})()
