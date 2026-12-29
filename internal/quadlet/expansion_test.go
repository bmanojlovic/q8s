package quadlet

import (
	"reflect"
	"testing"
)

func TestExpand(t *testing.T) {
	mapping := func(name string) string {
		values := map[string]string{
			"FOO":   "foo-value",
			"EMPTY": "",
			"BAR":   "bar-value",
			"A":     "a",
			"B":     "b",
		}
		if value, ok := values[name]; ok {
			return value
		}
		return "$(" + name + ")"
	}
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty input", input: "", want: ""},
		{name: "plain text", input: "plain text", want: "plain text"},
		{name: "simple reference", input: "x $(FOO) y", want: "x foo-value y"},
		{name: "multiple references", input: "$(FOO)-$(BAR)", want: "foo-value-bar-value"},
		{name: "adjacent references", input: "$(A)$(B)", want: "ab"},
		{name: "defined empty", input: "[$(EMPTY)]", want: "[]"},
		{name: "undefined stays literal", input: "$(MISSING)", want: "$(MISSING)"},
		{name: "mixed defined and undefined", input: "$(FOO) $(MISSING)", want: "foo-value $(MISSING)"},
		{name: "dollar escape", input: "$$", want: "$"},
		{name: "dollar escape around reference", input: "$$FOO and $(FOO)", want: "$FOO and foo-value"},
		{name: "escaped reference", input: "$$(FOO)", want: "$(FOO)"},
		{name: "triple dollar reference", input: "$$$(FOO)", want: "$foo-value"},
		{name: "quadruple dollar", input: "$$$$", want: "$$"},
		{name: "single dollar stays", input: "a$b", want: "a$b"},
		{name: "trailing dollar stays", input: "abc$", want: "abc$"},
		{name: "dollar before brace stays", input: "${FOO}", want: "${FOO}"},
		{name: "unterminated reference stays", input: "$(FOO", want: "$(FOO"},
		{name: "unterminated after text", input: "pre $(FOO post", want: "pre $(FOO post"},
		{name: "nested-looking input", input: "$($(FOO))", want: "$($(FOO))"},
		{name: "escaped nested-looking input", input: "$$($(FOO))", want: "$(foo-value)"},
		{name: "empty name", input: "$()", want: "$()"},
		{name: "reference with spaces in name", input: "$(F OO)", want: "$(F OO)"},
		{name: "parenthesis in name", input: "$(FOO(bar))", want: "$(FOO(bar))"},
		{name: "reference then escaped", input: "$(FOO)$$", want: "foo-value$"},
		{name: "escaped then reference", input: "$$$(FOO)", want: "$foo-value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Expand(tc.input, mapping); got != tc.want {
				t.Errorf("Expand(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestExpandTracked(t *testing.T) {
	values := map[string]string{"A": "one", "SECRET": "s3", "EMPTY": ""}
	get := func(name string) (string, bool) {
		v, ok := values[name]
		return v, ok
	}
	got, used := ExpandTracked("$$(SECRET) $(A) $(MISSING) $(SECRET) $(EMPTY)", get)
	if want := "$(SECRET) one $(MISSING) s3 "; got != want {
		t.Fatalf("ExpandTracked = %q, want %q", got, want)
	}
	wantUsed := []string{"A", "SECRET", "EMPTY"}
	if !reflect.DeepEqual(used, wantUsed) {
		t.Fatalf("used = %v, want %v", used, wantUsed)
	}
}
