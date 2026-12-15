package ui

// The per-path splice (ADR-0012 canvas amendment, #1077 slice 1): template
// proposals no longer replace the whole spec block with a struct-order
// re-marshal — they apply MINIMAL, leaf-addressed patches to the live
// source file. Two consequences:
//
//   - Review diffs contain exactly the edited fields, in the file's own
//     order — the reorder-noise class observed live on templates#3 dies.
//   - Comments, blank lines, quoting styles and even deliberate empty
//     markers (`model: ""`) outside a patched path survive byte-for-byte:
//     preservation is by construction, not by capture/re-attach (the #459
//     comment machinery is gone — it existed to survive the rewrite this
//     replaces).
//
// The file is edited as TEXT (yaml.v3 nodes are used only to LOCATE spans)
// because a node-tree re-marshal is lossy: it drops blank lines, normalizes
// inline-comment padding, and rewrites block scalars (caught live on
// harmostes-dev, #420). The #1077 guard pins byte-fidelity outside patched
// spans on real monorepo file shapes.

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	goyaml "gopkg.in/yaml.v3"
	sigsyaml "sigs.k8s.io/yaml"

	v1alpha1 "github.com/Harmostes/harmostes/api/v1alpha1"
)

// specPatch is one minimal edit relative to a spec mapping: a dotted path
// ("agent.thinking") with a set value, or a removal. specDiff produces at
// most one patch per path — paths are never nested in one another (the
// diff walks both trees in lockstep), so patches can be applied in any
// order.
type specPatch struct {
	op    string   // "set" | "remove"
	path  []string // relative to the spec mapping; leaf-addressed
	value any      // set payloads only
}

// normalizeSpecMap renders a typed spec as the JSON-tag projection the
// committed files speak, then prunes it SPARSE: nil values, empty strings,
// empty maps and empty sequences drop. Fields without omitempty (prepare,
// deploy) otherwise normalize into phantom keys (`prepare: {plugin: {}}`)
// that exist in no committed file — the diff would then emit deep paths
// through absent intermediates instead of one append at the real mapping.
// Meaningful scalars (false, 0) survive: an explicit "disabled" is a real
// setting (the old splice's pruneEmpty rule, now part of normalization).
func normalizeSpecMap(spec v1alpha1.WorkflowTemplateSpec) map[string]any {
	b, err := sigsyaml.Marshal(spec)
	if err != nil {
		return map[string]any{} // typed struct; unreachable
	}
	var m map[string]any
	if err := sigsyaml.Unmarshal(b, &m); err != nil {
		return map[string]any{} // our own output
	}
	pruneSparse(m)
	return m
}

// pruneSparse drops empty leaves recursively. Empty-container detection is
// two-pass per level: children pruned first, then empty children dropped.
func pruneSparse(m map[string]any) {
	for k, v := range m {
		switch t := v.(type) {
		case map[string]any:
			pruneSparse(t)
			if len(t) == 0 {
				delete(m, k)
			}
		case []any:
			for _, e := range t {
				if e, ok := e.(map[string]any); ok {
					pruneSparse(e)
				}
			}
			live := t[:0]
			for _, e := range t {
				if !isEmptySparse(e) {
					live = append(live, e)
				}
			}
			if len(live) == 0 {
				delete(m, k)
			} else {
				m[k] = live
			}
		default:
			if v == nil || v == "" {
				delete(m, k)
			}
		}
	}
}

func isEmptySparse(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	case string:
		return t == ""
	case nil:
		return true
	}
	return false
}

// specDiff emits the minimal patch set turning current into proposed.
// Map-shaped subtrees diff key-wise; every other shape (scalars, lists)
// diffs as one unit at its own path.
func specDiff(current, proposed v1alpha1.WorkflowTemplateSpec) []specPatch {
	var patches []specPatch
	diffNormalized(normalizeSpecMap(current), normalizeSpecMap(proposed), nil, &patches)
	return patches
}

func diffNormalized(cur, prop any, path []string, out *[]specPatch) {
	curMap, curIsMap := cur.(map[string]any)
	propMap, propIsMap := prop.(map[string]any)
	if curIsMap && propIsMap {
		keys := mapKeysSorted(curMap, propMap)
		for _, k := range keys {
			c, hasC := curMap[k]
			p, hasP := propMap[k]
			switch {
			case hasC && hasP:
				diffNormalized(c, p, childPath(path, k), out)
			case hasP:
				*out = append(*out, specPatch{op: "set", path: childPath(path, k), value: p})
			default:
				*out = append(*out, specPatch{op: "remove", path: childPath(path, k)})
			}
		}
		return
	}
	if curIsMap != propIsMap || !reflect.DeepEqual(cur, prop) {
		// Shape change or differing leaf/list — the proposed side wins.
		if prop == nil {
			*out = append(*out, specPatch{op: "remove", path: childPath(path, "")})
			return
		}
		*out = append(*out, specPatch{op: "set", path: childPath(path, ""), value: prop})
	}
}

// childPath copies the path before extending it: the emitted patches would
// otherwise SHARE the backing array — sibling recursions overwrite each
// other's last segment and every patch at a level collapses onto the last
// sibling's path (five distinct plugin leaves all patched "...timeout",
// caught by the leaf-roundtrip guard).
func childPath(path []string, k string) []string {
	out := make([]string, len(path)+1)
	copy(out, path)
	if k != "" {
		out[len(out)-1] = k
	} else {
		out = out[:len(out)-1]
	}
	return out
}

func mapKeysSorted(maps ...map[string]any) []string {
	seen := map[string]bool{}
	for _, m := range maps {
		for k := range m {
			seen[k] = true
		}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// patchEdit is one resolved line surgery: replace lines [start, end) with
// lines (an empty replacement deletes the span). A no-op edit (start < 0)
// removes an already-absent key and is skipped.
type patchEdit struct {
	start, end int // 0-based, end exclusive; -1/-1 = no-op
	lines      []string
}

// applySpecPatches applies patches to the raw YAML text at the mapping
// rootPath names (document mode: ["spec"]; values mode:
// [valuesKey, name]). Patches apply ONE AT A TIME, deepest target first,
// re-parsing before each: appends into nested mappings (gate.plugin vs
// agent) can share the same original-file line when every intervening
// mapping is a last child — a batched bottom-up splice would stack them
// flat and corrupt the nesting (caught by the leaf-roundtrip guard). The
// text outside patched spans is returned byte-identical, including
// comments yaml.v3 attributes to keys other than the ones edited.
func applySpecPatches(raw string, rootPath []string, patches []specPatch) (string, error) {
	if len(patches) == 0 {
		return raw, nil
	}
	ordered := make([]specPatch, len(patches))
	copy(ordered, patches)
	// Depth-DESC: inner mappings first, so an outer mapping's end position
	// is computed from text that already carries the inner insert.
	sort.SliceStable(ordered, func(i, j int) bool { return len(ordered[i].path) > len(ordered[j].path) })

	current := raw
	for _, p := range ordered {
		var root goyaml.Node
		if err := goyaml.Unmarshal([]byte(current), &root); err != nil {
			return "", fmt.Errorf("source file is not valid YAML: %w", err)
		}
		if len(root.Content) == 0 {
			return "", fmt.Errorf("source file is empty")
		}
		top := root.Content[0]
		if top.Kind != goyaml.MappingNode {
			return "", fmt.Errorf("source file is not a mapping — cannot apply patches")
		}
		lines := strings.Split(current, "\n")
		m, mEnd, err := locateMapping(top, rootPath, len(lines), lines)
		if err != nil {
			return "", err
		}
		edit, err := planPatch(m, mEnd, p, lines)
		if err != nil {
			return "", err
		}
		if edit.start < 0 {
			continue // removing an already-absent key: nothing to do
		}
		tail := append([]string{}, lines[edit.end:]...)
		lines = append(lines[:edit.start], append(edit.lines, tail...)...)
		current = strings.Join(lines, "\n")
	}
	return current, nil
}

// locateMapping walks rootPath from the document mapping, returning the
// mapping node at the end of the path and its block end (0-based
// exclusive). Each hop validates the node kind — a drifted file refuses
// loudly instead of corrupting a neighbour.
func locateMapping(top *goyaml.Node, rootPath []string, eof int, lines []string) (*goyaml.Node, int, error) {
	m := top
	mEnd := eof // the document mapping's last entry may run to EOF
	for _, seg := range rootPath {
		idx := keyIndex(m, seg)
		if idx < 0 {
			return nil, 0, fmt.Errorf("no %q mapping in the source file", seg)
		}
		_, end := entrySpan(m, idx, mEnd, lines)
		child := m.Content[idx+1]
		if child.Kind != goyaml.MappingNode {
			return nil, 0, fmt.Errorf("%q is not a mapping in the source file — the source has drifted", seg)
		}
		m, mEnd = child, end
	}
	return m, mEnd, nil
}

func keyIndex(m *goyaml.Node, key string) int {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return i
		}
	}
	return -1
}

// entrySpan returns the line span of the entry at keyIdx (0-based, end
// exclusive). yaml.v3 attaches head comments to the FOLLOWING key and
// reports key.Line as the key's own line, so the naive boundary
// (next sibling's line) would swallow the comment lines sitting above it
// (probed: they belong to the next entry, not this one) — the backward
// scan hands blank/comment lines directly above the next key to the next
// entry.
func entrySpan(m *goyaml.Node, keyIdx int, mEnd int, lines []string) (start, end int) {
	start = m.Content[keyIdx].Line - 1
	if keyIdx+2 < len(m.Content) {
		end = m.Content[keyIdx+2].Line - 1
	} else {
		end = mEnd
	}
	if end > len(lines) {
		end = len(lines)
	}
	for end > start && isBlankOrComment(lineAt(lines, end-1)) {
		end--
	}
	return start, end
}

func lineAt(lines []string, i int) string {
	if i < 0 || i >= len(lines) {
		return ""
	}
	return lines[i]
}

func isBlankOrComment(line string) bool {
	t := strings.TrimSpace(line)
	return t == "" || strings.HasPrefix(t, "#")
}

// planPatch resolves one patch against the mapping into a line surgery.
// Set on an existing key rebuilds exactly that entry's lines (key line and
// value block); set on an absent key appends the entry at the mapping's
// end; remove deletes the span. Intermediate path segments always exist —
// specDiff walks both trees in lockstep, so a missing segment means a
// drifted file and refuses.
func planPatch(m *goyaml.Node, mEnd int, p specPatch, lines []string) (patchEdit, error) {
	node, idx, end := m, -1, mEnd
	for level, seg := range p.path {
		if idx = keyIndex(node, seg); idx < 0 {
			if level == len(p.path)-1 {
				break // absent leaf — handled below (append or no-op)
			}
			return patchEdit{}, fmt.Errorf("patch path %q: no intermediate key %q — the source has drifted", strings.Join(p.path, "."), seg)
		}
		if level < len(p.path)-1 {
			child := node.Content[idx+1]
			if child.Kind != goyaml.MappingNode {
				return patchEdit{}, fmt.Errorf("patch path %q: %q is not a mapping", strings.Join(p.path, "."), seg)
			}
			_, end = entrySpan(node, idx, end, lines)
			node = child
			continue
		}
	}
	last := len(p.path) - 1
	leaf := p.path[last]

	if idx < 0 {
		// Absent leaf.
		if p.op == "remove" {
			return patchEdit{start: -1, end: -1}, nil // already absent — no-op
		}
		if len(node.Content) > 0 {
			_, send := entrySpan(node, len(node.Content)-2, end, lines)
			indent := entryIndentOf(lines, node, len(node.Content)-2)
			return patchEdit{start: send, end: send, lines: renderEntryLines(leaf, p.value, indent, "", "")}, nil
		}
		// Appending into an EMPTY mapping: the mapping renders inline
		// (`key: {}`), so the parent entry itself must grow a block.
		return patchEdit{}, fmt.Errorf("patch path %q: cannot append into an empty mapping — propose the field through the document editor", strings.Join(p.path, "."))
	}

	start, send := entrySpan(node, idx, end, lines)
	if p.op == "remove" {
		return patchEdit{start: start, end: send}, nil
	}
	indent := entryIndentOf(lines, node, idx)
	// Comments are KEY-scoped (the #459 rule, carried into the patch
	// model): a changed value keeps the entry's line comment — the comment
	// documents the key's intent, not the literal value.
	val := node.Content[idx+1]
	return patchEdit{start: start, end: send, lines: renderEntryLines(leaf, p.value, indent, val.LineComment, val.FootComment)}, nil
}

// entryIndentOf reads the key line's indent (the file's own convention —
// appended entries match their neighbours).
func entryIndentOf(lines []string, m *goyaml.Node, keyIdx int) int {
	line := lineAt(lines, m.Content[keyIdx].Line-1)
	return len(line) - len(strings.TrimLeft(line, " "))
}

// renderEntryLines renders one mapping entry: `key: <scalar>` for scalars,
// `key:` plus an indented block for maps and sequences (the monorepo
// files' shape: dash at body indent). The value renders through the same
// sigsyaml pipeline the canonical no-op comparison uses, so the MR body
// diff and the committed bytes cannot disagree about what was written.
func renderEntryLines(key string, value any, indent int, lineComment, footComment string) []string {
	pad := strings.Repeat(" ", indent)
	rendered := renderValue(value)
	if lc := strings.TrimSpace(lineComment); lc != "" {
		rendered[0] += " " + lc
	}
	// Inline only for true scalars — maps and sequences ALWAYS render as
	// blocks: a one-entry map would inline to the invalid `cache: pvc: x`,
	// a one-item sequence to the invalid `key: - x`.
	switch value.(type) {
	case map[string]any, []any:
	default:
		if len(rendered) == 1 {
			return []string{pad + key + ": " + rendered[0]}
		}
	}
	out := []string{pad + key + ":"}
	for _, l := range rendered {
		if strings.TrimSpace(l) == "" {
			out = append(out, "")
			continue
		}
		out = append(out, pad+"  "+l)
	}
	if fc := strings.TrimSpace(footComment); fc != "" {
		out = append(out, pad+"  "+fc)
	}
	return out
}

// renderValue renders one YAML value at column 0: scalars as their plain
// form, maps and sequences as block text split into lines.
func renderValue(value any) []string {
	b, err := sigsyaml.Marshal(value)
	if err != nil {
		return []string{"(unrenderable: " + err.Error() + ")"} // map[string]any input; unreachable
	}
	text := strings.TrimRight(string(b), "\n")
	return strings.Split(text, "\n")
}
