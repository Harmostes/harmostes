package scope

import "testing"

func TestSlugFoldsToGrammarSafeComponent(t *testing.T) {
	cases := map[string]string{
		"Harmostes/harmostes.wiki": "harmostes-harmostes-wiki",
		"acme/widget":              "acme-widget",
		"my/org-widgets":           "my-org-widgets",
		"  Weird__Name/..x  ":      "weird-name-x",
		"":                         "repo",
	}
	for in, want := range cases {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
		if !Valid("wiki-" + Slug(in)) {
			t.Errorf("Slug(%q) produced a grammar-violating scope", in)
		}
	}
}

func TestShortSHAFoldsHexOnly(t *testing.T) {
	cases := map[string]string{
		"abc1234def0fffffff": "abc1234def0f",
		"ABC1234DEF0":        "abc1234def0",
		"zzzz":               "nosha",
		"":                   "nosha",
	}
	for in, want := range cases {
		if got := ShortSHA(in); got != want {
			t.Errorf("ShortSHA(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidRejectsGrammarViolations(t *testing.T) {
	for _, bad := range []string{"", "Upper", "9lead", "has space", "has/slash", "a" + string(make([]byte, 64))} {
		if Valid(bad) {
			t.Errorf("Valid(%q) = true, want false", bad)
		}
	}
	if !Valid("wiki-ok-1") {
		t.Error("valid scope rejected")
	}
}
