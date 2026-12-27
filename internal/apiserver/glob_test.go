package apiserver

import "testing"

func TestGlob(t *testing.T) {
	for _, tc := range []struct {
		glob, path string
		want       bool
	}{
		{"", "a/b.md", true},
		{"*.pdf", "a/b.PDF", true},
		{"*.pdf", "a/b.pdf.md", false},
		{"b.md", "a/b.md", true},
		{"a/*.md", "a/b.md", true},
		{"/a/*.md", "x/a/b.md", false},
		{"a/*.md", "a/b/c.md", false},
		{"a/**/*.md", "a/c.md", true},
		{"a/**/*.md", "a/b/b/c.md", true},
		{"**/c.md", "c.md", true},
		{"a/", "a/b/c.md", true},
		{"/b.md", "a/b.md", false},
		{"!*.md", "a/b.md", false},
		{"!a/**", "b/c", true},
		{"?.md", "\u00e9.md", true},
		{"cafe\u0301*", "caf\u00e9.md", true},
		{"[a-c].md", "b.md", true},
		{"[!a-c].md", "b.md", false},
		{"[a^].md", "^.md", true},
		{"x.{jpg,png}", "x.png", true},
		{"x.{jpg,png}", "x.gif", false},
		{`\[a\].md`, "[a].md", true},
		{"a+b(c).md", "a+b(c).md", true},
		{"*", "a\nb", true},
	} {
		matches, err := newGlob(tc.glob)
		if err != nil || matches(tc.path) != tc.want {
			t.Errorf("%q, %q: %v, not %v", tc.glob, tc.path, err, tc.want)
		}
	}
	for _, glob := range []string{"[a", "[]", "{a,b", `a\`, "!", "/", "[z-a]"} {
		if _, err := newGlob(glob); err == nil {
			t.Errorf("%q is valid", glob)
		}
	}
}

func TestShortSize(t *testing.T) {
	for size, want := range map[int64]string{0: "0 B", 999: "999 B", 1000: "1.0 KB", 9949: "9.9 KB", 9960: "10 KB", 999499: "999 KB", 999500: "1.0 MB", 1234567: "1.2 MB", 5e9: "5.0 GB", 5e12: "5000 GB"} {
		if got := shortSize(size); got != want {
			t.Errorf("%d: %s, want %s", size, got, want)
		}
	}
}
