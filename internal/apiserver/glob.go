package apiserver

import (
	"fmt"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// newGlob returns a function that reports whether a file matches a pattern like those of
// search_notes: without a slash, it is for the name of the file, otherwise for its whole
// path in the vault. ** also matches slashes, and a leading ! means all other files. Unlike
// there, letter case does not matter, as everywhere in find_notes. An empty pattern matches
// all.
func newGlob(pattern string) (func(vaultPath string) bool, error) {
	return compileGlob(pattern, "(?is)")
}

// newSearchGlob is newGlob with the rules of ripgrep, which search_notes has: letter case
// matters, and a folder that is left out is left out with everything in it.
func newSearchGlob(pattern string) (func(vaultPath string) bool, error) {
	if !strings.HasPrefix(pattern, "!") {
		return compileGlob(pattern, "(?s)")
	}
	matches, err := compileGlob(strings.TrimSuffix(pattern, "/"), "(?s)")
	if err != nil {
		return nil, err
	}
	return func(vaultPath string) bool {
		for ; vaultPath != "."; vaultPath = path.Dir(vaultPath) {
			if !matches(vaultPath) {
				return false
			}
		}
		return true
	}, nil
}

// compileGlob takes the flags for the regular expression.
func compileGlob(pattern string, flags string) (func(vaultPath string) bool, error) {
	if pattern == "" {
		return func(string) bool { return true }, nil
	}
	rest, others := strings.CutPrefix(norm.NFC.String(pattern), "!")
	whole := strings.Contains(rest, "/")
	rest = strings.TrimPrefix(rest, "/")
	if strings.HasSuffix(rest, "/") {
		rest += "**"
	}
	expression, ok := globRegexp(rest)
	compiled, err := regexp.Compile(flags + expression)
	if !ok || err != nil || rest == "" {
		return nil, errHTTP(http.StatusBadRequest, "invalid glob", `Use a pattern such as *.pdf, photos/** or *.{jpg,png}. Put a backslash before a character that you mean literally, such as \[.`)
	}
	return func(vaultPath string) bool {
		vaultPath = norm.NFC.String(vaultPath)
		if !whole {
			vaultPath = path.Base(vaultPath)
		}
		return compiled.MatchString(vaultPath) != others
	}, nil
}

// globRegexp reports false if a bracket, a brace or a backslash is not complete.
func globRegexp(glob string) (string, bool) {
	var out strings.Builder
	out.WriteString(`^`)
	braces := false
	for i := 0; i < len(glob); i++ {
		switch c := glob[i]; {
		case strings.HasPrefix(glob[i:], "**/") && (i == 0 || glob[i-1] == '/'):
			out.WriteString(`(?:.*/)?`)
			i += 2
		case strings.HasPrefix(glob[i:], "**"):
			out.WriteString(`.*`)
			i++
		case c == '*':
			out.WriteString(`[^/]*`)
		case c == '?':
			out.WriteString(`[^/]`)
		case c == '[':
			end := strings.IndexByte(glob[i+1:], ']')
			if end <= 0 {
				return "", false
			}
			class := glob[i+1 : i+1+end]
			if class[0] == '!' {
				class = "^" + class[1:]
			}
			out.WriteString("[" + strings.NewReplacer(`\`, `\\`, `[`, `\[`).Replace(class) + "]")
			i += end + 1
		case c == '{' && !braces:
			out.WriteString(`(?:`)
			braces = true
		case c == '}' && braces:
			out.WriteString(`)`)
			braces = false
		case c == ',' && braces:
			out.WriteString(`|`)
		case c == '\\':
			if i++; i == len(glob) {
				return "", false
			}
			out.WriteString(regexp.QuoteMeta(glob[i : i+1]))
		default:
			// Byte by byte is fine: QuoteMeta only changes ASCII.
			out.WriteString(regexp.QuoteMeta(glob[i : i+1]))
		}
	}
	out.WriteString(`$`)
	return out.String(), !braces
}

// shortSize is for lists.
func shortSize(size int64) string {
	value := float64(size)
	unit := 0
	for units := []string{"B", "KB", "MB", "GB"}; ; unit++ {
		switch {
		case value >= 999.5 && unit < len(units)-1:
			value /= 1000
		case unit == 0 || value >= 9.95:
			return fmt.Sprintf("%.0f %s", value, units[unit])
		default:
			return fmt.Sprintf("%.1f %s", value, units[unit])
		}
	}
}

// findFiles is Find with letter case ignored, for a glob only files, and "/" for all folders.
// find_notes and get_download_url both use it, so an agent gets the files that it has seen.
func (m *Manager) findFiles(folder string, pattern string, glob string) ([]EntryDTO, error) {
	matches, err := newGlob(glob)
	if err != nil {
		return nil, err
	}
	if folder == "/" {
		folder = ""
	}
	entries, err := m.Find(folder, pattern, true)
	if err != nil || glob == "" {
		return entries, err
	}
	return slices.DeleteFunc(entries, func(entry EntryDTO) bool { return entry.Type != "file" || !matches(entry.Path) }), nil
}
