// Package scope holds the Knowledge Scope identity grammar: how a scope
// name is derived, folded, and validated (ADR-0028 §2 — one SQLite file
// per scope, so the name IS a filename).
//
// One folding, both directions (KS-8): the WRITE side mints a scope from
// an unfolded identity (a repo, a revision), the READ side re-derives the
// same scope from the same identity. Two folding functions is how scopes
// stop matching, so the folding lives here and every importer and query
// surface delegates to it.
package scope

import (
	"regexp"
	"strings"
)

// NameRX is the store's scope grammar: one SQLite file per scope, so the
// name must be a safe filename component. Keep the two in agreement — the
// store validates again at Open (defense in depth, not drift: this copy
// exists so ScopeFor can TRUNCATE within the grammar deterministically
// instead of letting Open reject a generated name).
var NameRX = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// MaxLen is the grammar's total length budget (63 chars: the leading
// letter + 62).
const MaxLen = 63

// Slug folds an arbitrary identity string (repo owner/name, …) into a
// scope-name component: lowercase, everything outside [a-z0-9] folds to
// '-', runs collapsed, trimmed. Never empty (the grammar requires a
// leading letter and a caller needs a component to put in the name).
func Slug(s string) string {
	s = strings.ToLower(s)
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		default:
			return '-'
		}
	}, s)
	s = strings.Trim(s, "-")
	if s == "" {
		return "repo"
	}
	// No double hyphens: the grammar allows them, but compactness keeps
	// more of the slug inside the 63-char budget.
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '-' }), "-")
}

// ShortSHA is the revision identity: hex chars only, truncated to 12 —
// the scope key's suffix. Two identity functions is how scopes stop
// matching, so every caller folds a SHA through here. Garbage folds to
// "nosha" — callers that validate pins must reject before calling.
func ShortSHA(sha string) string {
	s := strings.ToLower(sha)
	s = strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			return r
		}
		return -1
	}, s)
	if len(s) > 12 {
		s = s[:12]
	}
	if s == "" {
		s = "nosha"
	}
	return s
}

// Valid reports whether name satisfies the store's scope grammar.
func Valid(name string) bool { return NameRX.MatchString(name) }
