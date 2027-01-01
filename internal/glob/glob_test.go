package glob

import "testing"

func TestMatch(t *testing.T) {
	cases := []struct {
		patterns []string
		path     string
		want     bool
	}{
		{[]string{"**"}, "a", true},
		{[]string{"**"}, "a/b/c.ts", true},
		{[]string{"src"}, "src/a.ts", true},
		{[]string{"src"}, "src", true},
		{[]string{"src"}, "srcx/a.ts", false},
		{[]string{"src/**"}, "src/a/b.ts", true},
		{[]string{"src/**"}, "src", true},
		{[]string{"src/**"}, "lib/a.ts", false},
		{[]string{"*.md"}, "README.md", true},
		{[]string{"*.md"}, "docs/README.md", false},
		{[]string{"**/*.md"}, "docs/README.md", true},
		{[]string{"**/*.md"}, "README.md", true},
		{[]string{"**/*.test.ts"}, "src/x/y.test.ts", true},
		{[]string{"**/*.test.ts"}, "src/x/y.ts", false},
		{[]string{"src/**/*.test.ts"}, "src/y.test.ts", true},
		{[]string{"src/**/*.test.ts"}, "src/a/b/y.test.ts", true},
		{[]string{"src/**/*.test.ts"}, "test/y.test.ts", false},
		{[]string{"**", "!docs/**"}, "docs/a.md", false},
		{[]string{"**", "!docs/**"}, "src/a.ts", true},
		{[]string{"**", "!**/*.md", "README.md"}, "README.md", true},
		{[]string{"**", "!**/*.md", "README.md"}, "docs/x.md", false},
		{[]string{"a?c"}, "abc", true},
		{[]string{"a?c"}, "a/c", false},
		{[]string{"file[0-9].txt"}, "file7.txt", true},
		{[]string{"file[!0-9].txt"}, "file7.txt", false},
		{[]string{"a.b"}, "aXb", false},
		{[]string{"**/node_modules"}, "packages/a/node_modules/x/index.js", true},
		{[]string{"./src/"}, "src/a.ts", true},
		{nil, "anything", false},
	}
	for _, c := range cases {
		s, err := Compile(c.patterns)
		if err != nil {
			t.Fatalf("compile %v: %v", c.patterns, err)
		}
		if got := s.Match(c.path); got != c.want {
			t.Errorf("Match(%v, %q) = %v, want %v", c.patterns, c.path, got, c.want)
		}
	}
}

func TestCompileErrors(t *testing.T) {
	for _, p := range []string{"", "!", "a[bc"} {
		if _, err := Compile([]string{p}); err == nil {
			t.Errorf("Compile(%q): want error", p)
		}
	}
}
