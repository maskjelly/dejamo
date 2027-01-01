// Package glob matches repository-relative paths against ordered pattern
// lists. Paths and patterns always use forward slashes and are anchored at
// the repository root.
//
// Syntax:
//
//	**        any number of path segments, including none
//	*         any run of characters inside one segment
//	?         one character inside one segment
//	[abc]     a character class inside one segment
//	!pattern  removes what an earlier pattern added
//
// A pattern that matches a directory also matches everything below it, so
// "src" and "src/**" select the same files. In a list the last pattern that
// matches a path decides whether the path is selected.
package glob

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Set is a compiled, ordered pattern list.
type Set struct {
	patterns []string
	rules    []rule
}

type rule struct {
	negate bool
	re     *regexp.Regexp
}

// Compile builds a Set. An empty list selects nothing.
func Compile(patterns []string) (*Set, error) {
	s := &Set{patterns: append([]string(nil), patterns...)}
	for _, p := range patterns {
		raw := p
		neg := false
		if strings.HasPrefix(p, "!") {
			neg = true
			p = p[1:]
		}
		p = strings.TrimPrefix(p, "./")
		p = strings.TrimPrefix(p, "/")
		p = strings.TrimSuffix(p, "/")
		if p == "" {
			return nil, fmt.Errorf("glob: empty pattern %q", raw)
		}
		src, err := translate(p)
		if err != nil {
			return nil, fmt.Errorf("glob: %q: %w", raw, err)
		}
		re, err := regexp.Compile(src)
		if err != nil {
			return nil, fmt.Errorf("glob: %q: %w", raw, err)
		}
		s.rules = append(s.rules, rule{negate: neg, re: re})
	}
	return s, nil
}

// MustCompile is Compile for patterns known to be valid.
func MustCompile(patterns []string) *Set {
	s, err := Compile(patterns)
	if err != nil {
		panic(err)
	}
	return s
}

// Patterns returns the patterns the Set was compiled from.
func (s *Set) Patterns() []string { return append([]string(nil), s.patterns...) }

// Match reports whether path is selected.
func (s *Set) Match(path string) bool {
	in := false
	for _, r := range s.rules {
		if r.re.MatchString(path) {
			in = !r.negate
		}
	}
	return in
}

func translate(p string) (string, error) {
	var b strings.Builder
	// (?s): a file name may contain a newline, and "**" must still match it.
	b.WriteString("(?s)^")
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		last := i == len(segs)-1
		if seg == "**" {
			if last {
				// "a/**" matches a itself and everything below; the
				// trailing group below already covers "everything below".
				if i == 0 {
					b.WriteString(".*")
				} else {
					// drop the slash written by the previous segment
					s := b.String()
					b.Reset()
					b.WriteString(strings.TrimSuffix(s, "/"))
					b.WriteString("(?:/.*)?")
				}
				b.WriteString("$")
				return b.String(), nil
			}
			b.WriteString("(?:.*/)?")
			continue
		}
		part, err := translateSegment(seg)
		if err != nil {
			return "", err
		}
		b.WriteString(part)
		if !last {
			b.WriteString("/")
		}
	}
	// a match on a directory selects everything below it
	b.WriteString("(?:/.*)?$")
	return b.String(), nil
}

func translateSegment(seg string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch c {
		case '*':
			b.WriteString("[^/]*")
		case '?':
			b.WriteString("[^/]")
		case '[':
			end := strings.IndexByte(seg[i+1:], ']')
			if end < 0 {
				return "", fmt.Errorf("unclosed character class")
			}
			class := seg[i+1 : i+1+end]
			if class == "" {
				return "", fmt.Errorf("empty character class")
			}
			if class[0] == '!' {
				class = "^" + class[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
			i += end + 1
		default:
			// Copy a whole character, not a byte: a non-ASCII name must
			// match itself.
			_, size := utf8.DecodeRuneInString(seg[i:])
			b.WriteString(regexp.QuoteMeta(seg[i : i+size]))
			i += size - 1
		}
	}
	return b.String(), nil
}
