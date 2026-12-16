package graph

import (
	"bytes"
	"text/template"
)

// newGrammarTemplate parses tmpl with the kernel-wide template grammar,
// shared by EVERY template evaluator in the package: resolveTemplate
// (node config strings) and evaluateCondition (branch nodes, edge When
// expressions). One grammar for all evaluators is the #1083 invariant —
// the fix was made repo-wide precisely so a template author's grammar
// never depends on which field they wrote it in.
//
// Two grammars, one truth. The documented author-facing form
// {{ nodes.<id>.outputs.<name> }} (wiki Node-Type-Reference) and the
// historic {{ .Nodes.<id>.<output> }} form every fleet template ships. The
// documented form parses as a NILADIC FUNCTION `nodes` with the field chain
// applied to its result — a bare identifier is never field access in
// text/template, which is exactly why the documented form never resolved
// against the data struct alone. Map keys all the way down, so no exported
// struct fields are needed. An unknown node or output renders <no value>;
// each evaluator decides what that means for its context (config strings:
// the shape checkResolved rejects; conditions: a non-"true" result).
func newGrammarTemplate(name, tmpl string, inputs map[string]NodeOutputs) (*template.Template, map[string]any, error) {
	nodes := make(map[string]any, len(inputs))
	for id, outs := range inputs {
		nodes[id] = map[string]any{"outputs": outs}
	}
	t, err := template.New(name).Funcs(template.FuncMap{
		"nodes": func() map[string]any { return nodes },
	}).Parse(tmpl)
	if err != nil {
		return nil, nil, err
	}
	data := map[string]any{
		"Nodes": inputs,
	}
	return t, data, nil
}

// renderGrammar executes a grammar-parsed template against inputs. The
// bool reports render failure; callers keep their own error posture (
// resolveTemplate returns the original string, evaluateCondition returns
// false).
func renderGrammar(t *template.Template, data map[string]any) (string, bool) {
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", false
	}
	return buf.String(), true
}
