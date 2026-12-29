package quadlet

import "strings"

// expansionToken is one piece of an expanded string: either literal text or a
// resolved $(NAME) reference. Undefined references are emitted as literal
// text by scanExpansion so callers that join the tokens get the Kubernetes
// behaviour of leaving them unchanged.
type expansionToken struct {
	literal string
	isRef   bool
	name    string
	value   string
}

// scanExpansion scans input with the algorithm of Kubernetes' forked
// third_party/golang/expansion package: $(NAME) references are resolved
// through lookup, $$ is an escaped dollar sign, a dollar not followed by (
// or $ stays, and an unterminated $( stays literally.
func scanExpansion(input string, lookup func(string) (string, bool)) []expansionToken {
	var tokens []expansionToken
	var literal strings.Builder

	flushLiteral := func() {
		if literal.Len() > 0 {
			tokens = append(tokens, expansionToken{literal: literal.String()})
			literal.Reset()
		}
	}
	writeRange := func(start, end int) {
		if end > start {
			literal.WriteString(input[start:end])
		}
	}

	checkpoint := 0
	for cursor := 0; cursor < len(input); cursor++ {
		if input[cursor] != '$' {
			continue
		}
		if cursor+1 < len(input) && input[cursor+1] == '$' {
			writeRange(checkpoint, cursor)
			literal.WriteByte('$')
			cursor++
			checkpoint = cursor + 1
			continue
		}
		if cursor+1 >= len(input) || input[cursor+1] != '(' {
			continue
		}
		closeOffset := strings.IndexByte(input[cursor+2:], ')')
		if closeOffset < 0 {
			continue
		}
		name := input[cursor+2 : cursor+2+closeOffset]
		writeRange(checkpoint, cursor)
		value, ok := lookup(name)
		if ok {
			flushLiteral()
			tokens = append(tokens, expansionToken{isRef: true, name: name, value: value})
		} else {
			literal.WriteString("$(")
			literal.WriteString(name)
			literal.WriteByte(')')
		}
		cursor = cursor + 2 + closeOffset
		checkpoint = cursor + 1
	}
	writeRange(checkpoint, len(input))
	flushLiteral()
	return tokens
}

// Expand replaces $(NAME) references in input using mapping, following the
// Kubernetes expansion rules. mapping is called for every syntactically
// complete reference; returning "$("+name+")" for an unknown name leaves the
// reference untouched, matching Kubernetes' expansion.MappingFuncFor.
func Expand(input string, mapping func(string) string) string {
	tokens := scanExpansion(input, func(name string) (string, bool) {
		return mapping(name), true
	})
	var out strings.Builder
	for _, token := range tokens {
		if token.isRef {
			out.WriteString(token.value)
		} else {
			out.WriteString(token.literal)
		}
	}
	return out.String()
}

// ExpandTracked expands input using lookup and also returns the names of the
// defined variables that were referenced, in order. Undefined references stay
// literally as $(NAME) and are not reported in used.
func ExpandTracked(input string, lookup func(string) (string, bool)) (string, []string) {
	var used []string
	tokens := scanExpansion(input, func(name string) (string, bool) {
		value, ok := lookup(name)
		if ok {
			used = append(used, name)
		}
		return value, ok
	})
	var out strings.Builder
	for _, token := range tokens {
		if token.isRef {
			out.WriteString(token.value)
		} else {
			out.WriteString(token.literal)
		}
	}
	return out.String(), used
}

// MappingForEnv returns the Kubernetes environment mapping function for the
// given values: defined names expand to their value, undefined ones stay as
// $(NAME).
func MappingForEnv(values map[string]string) func(string) string {
	return func(name string) string {
		if value, ok := values[name]; ok {
			return value
		}
		return "$(" + name + ")"
	}
}
