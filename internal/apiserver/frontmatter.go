package apiserver

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
)

const (
	maxFrontmatter = 64 << 10 // from the start of the note, with both lines ---
	// An alias (*name) repeats what its anchor has, so a small text can stand for a huge
	// one. The YAML package has no limit for that if it returns nodes.
	maxPropertyBytes = 4 * maxFrontmatter // of all values, with aliases replaced
	maxPropertyDepth = 32
)

var (
	errNotClosed     = errors.New("the properties are not closed")
	errBadProperties = errors.New("the properties are not a valid YAML mapping")
)

// Properties are the properties of a note, or a mapping in one of them, in their order.
type Properties []property

type property struct {
	name  string
	value propertyValue
}

// propertyValue is a scalar, a list or a mapping.
type propertyValue struct {
	text   string          // of a scalar, as it is in the note
	scalar any             // the same for JSON: nil, a bool, a json.Number or text
	list   []propertyValue // nil for the others
	object Properties      // the same
}

func (p Properties) MarshalJSON() ([]byte, error) {
	var out bytes.Buffer
	out.WriteByte('{')
	for i, property := range p {
		if i > 0 {
			out.WriteByte(',')
		}
		name, err := json.Marshal(property.name)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(property.value)
		if err != nil {
			return nil, err
		}
		out.Write(name)
		out.WriteByte(':')
		out.Write(value)
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

func (v propertyValue) MarshalJSON() ([]byte, error) {
	switch {
	case v.list != nil:
		return json.Marshal(v.list)
	case v.object != nil:
		return json.Marshal(v.object)
	}
	return json.Marshal(v.scalar)
}

// empty reports whether a property with this value counts as missing.
func (v propertyValue) empty() bool {
	switch {
	case v.list != nil:
		for _, element := range v.list {
			if !element.empty() {
				return false
			}
		}
		return true
	case v.object != nil:
		return len(v.object) == 0
	}
	return v.scalar == nil || strings.TrimSpace(v.text) == ""
}

// inline returns the value on one line. Text that would look like something else is quoted:
// a line break in a note must not begin what looks like another note.
func (v propertyValue) inline(nested bool) string {
	var parts []string
	switch {
	case v.list != nil:
		for _, element := range v.list {
			parts = append(parts, element.inline(true))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case v.object != nil:
		for _, property := range v.object {
			parts = append(parts, inlineText(property.name, true)+": "+property.value.inline(true))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return inlineText(v.text, nested)
}

func inlineText(text string, nested bool) string {
	text = strings.TrimSpace(text)
	breaks := func(c rune) bool { return unicode.IsControl(c) || c == '\u2028' || c == '\u2029' }
	if strings.ContainsFunc(text, breaks) || nested && (text == "" || strings.ContainsAny(text, `,[]{}"`)) {
		return strconv.Quote(text)
	}
	return text
}

// readProperties reads the properties at the start of a note, and nothing after them. A
// note without any has none, which is not an error. The other errors are errNotClosed,
// errBadProperties, and those of r.
func readProperties(r io.Reader) (Properties, error) {
	limited := &io.LimitedReader{R: r, N: maxFrontmatter + 1}
	reader := bufio.NewReader(limited)
	if mark, err := reader.Peek(3); err == nil && string(mark) == "\ufeff" {
		_, _ = reader.Discard(3)
	}
	// Most notes without properties end here, whatever the length of their first line.
	if start, err := reader.Peek(3); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	} else if string(start) != "---" {
		return nil, nil
	}
	var text []byte
	for first := true; ; first = false {
		line, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		tooLong := limited.N == 0 && reader.Buffered() == 0
		border := string(bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))) == "---"
		switch {
		case first && !border:
			return nil, nil
		case border && !first && !tooLong:
			return parseProperties(text)
		case err != nil || tooLong:
			return nil, errNotClosed
		case !first:
			text = append(text, line...)
		}
	}
}

func parseProperties(text []byte) (out Properties, err error) {
	defer func() {
		// A bug of the YAML package must not make a note stop all queries.
		if problem := recover(); problem != nil {
			out, err = nil, fmt.Errorf("%w: %v", errBadProperties, problem)
		}
	}()
	decoder := yaml.NewDecoder(bytes.NewReader(text))
	var document, more yaml.Node
	if err := decoder.Decode(&document); errors.Is(err, io.EOF) {
		return nil, nil // nothing, or only comments
	} else if err != nil {
		return nil, fmt.Errorf("%w: %w", errBadProperties, err)
	}
	if err := decoder.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: something follows it", errBadProperties)
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, errBadProperties
	}
	left := propertyBudget(maxPropertyBytes)
	value, err := left.convert(document.Content[0], 0)
	return value.object, err
}

// propertyBudget is how many bytes of values the properties of a note may still have.
type propertyBudget int

func (b *propertyBudget) spend(n int) error {
	if *b -= propertyBudget(n); *b < 0 {
		return fmt.Errorf("%w: too much text through aliases", errBadProperties)
	}
	return nil
}

func (b *propertyBudget) convert(node *yaml.Node, depth int) (propertyValue, error) {
	if node.Kind == yaml.AliasNode {
		node = node.Alias // which can contain this alias
	}
	if depth > maxPropertyDepth {
		return propertyValue{}, fmt.Errorf("%w: nested too deeply", errBadProperties)
	}
	if err := b.spend(1 + len(node.Value)); err != nil {
		return propertyValue{}, err
	}
	switch node.Kind {
	case yaml.SequenceNode:
		out := propertyValue{list: []propertyValue{}}
		for _, child := range node.Content {
			element, err := b.convert(child, depth+1)
			if err != nil {
				return propertyValue{}, err
			}
			out.list = append(out.list, element)
		}
		return out, nil
	case yaml.MappingNode:
		out := propertyValue{object: Properties{}}
		names := map[string]bool{}
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, err := b.convert(node.Content[i], depth+1)
			if err != nil {
				return propertyValue{}, err
			}
			name := key.text
			if key.list != nil || key.object != nil { // such as {{title}} in a template
				name = key.inline(true)
			}
			if err := b.spend(len(name)); err != nil {
				return propertyValue{}, err
			}
			if names[name] {
				return propertyValue{}, fmt.Errorf("%w: %q is there twice", errBadProperties, name)
			}
			names[name] = true
			value, err := b.convert(node.Content[i+1], depth+1)
			if err != nil {
				return propertyValue{}, err
			}
			out.object = append(out.object, property{name, value})
		}
		return out, nil
	}
	return propertyValue{text: node.Value, scalar: jsonScalar(node)}, nil
}

var (
	numberPattern     = regexp.MustCompile(`^([-+]?)([0-9]*)(?:\.([0-9]*))?([eE][-+]?[0-9]+)?$`)
	jsonNumberPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][-+]?[0-9]+)?$`)
	leadingZero       = regexp.MustCompile(`^[-+]?0[0-9]`)
)

// jsonScalar returns a number that JSON cannot have, such as 0x1F or 007, as text.
func jsonScalar(node *yaml.Node) any {
	switch node.ShortTag() {
	case "!!null":
		return nil
	case "!!bool":
		if strings.EqualFold(node.Value, "true") {
			return true
		}
		if strings.EqualFold(node.Value, "false") {
			return false
		}
	case "!!int", "!!float":
		if jsonNumberPattern.MatchString(node.Value) {
			return json.Number(node.Value)
		}
		if number, ok := plainNumber(node.Value); ok && !leadingZero.MatchString(node.Value) {
			return json.Number(number) // +5 or .5
		}
	}
	return node.Value
}

// plainNumber returns the one way to write a number without an exponent, so that equal
// numbers are equal texts. It is exact, unlike a float64.
func plainNumber(text string) (string, bool) {
	parts := numberPattern.FindStringSubmatch(text)
	if parts == nil || parts[2] == "" && parts[3] == "" {
		return "", false
	}
	if parts[4] != "" {
		// A float64 has 15 exact digits. A longer number is compared as text.
		if len(strings.TrimLeft(parts[2]+parts[3], "0")) > 15 {
			return "", false
		}
		number, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return "", false
		}
		return plainNumber(strconv.FormatFloat(number, 'f', -1, 64))
	}
	number, fraction := strings.TrimLeft(parts[2], "0"), strings.TrimRight(parts[3], "0")
	if number == "" {
		number = "0"
	}
	if fraction != "" {
		number += "." + fraction
	}
	if parts[1] == "-" && number != "0" {
		number = "-" + number
	}
	return number, true
}

// condition is what a property is compared with. One of the values has to match.
type condition struct {
	name   string
	values []wantedValue
}

type wantedValue struct {
	text   string // without the # of a tag
	bare   string // text without [[ ]]
	target string // of a link, or text without .md, for comparing with links
}

func newWantedValue(name string, text string) wantedValue {
	text = scalarText(name, text)
	out := wantedValue{text: text, bare: text, target: trimMarkdown(text)}
	if inner, ok := linkText(text); ok {
		out.bare = inner
		out.target, _ = cutLink(inner)
	}
	return out
}

func (c condition) matches(properties Properties) bool {
	for _, property := range properties {
		if strings.EqualFold(strings.TrimSpace(property.name), c.name) && c.matchesValue(property.value) {
			return true
		}
	}
	return false
}

func (c condition) matchesValue(value propertyValue) bool {
	for _, element := range value.list {
		if c.matchesValue(element) {
			return true
		}
	}
	if value.list != nil || value.object != nil || value.empty() {
		return false
	}
	text := scalarText(c.name, value.text)
	for _, wanted := range c.values {
		if wanted.matches(text) {
			return true
		}
	}
	return false
}

func (w wantedValue) matches(text string) bool {
	if sameText(text, w.text) || sameText(text, w.bare) {
		return true
	}
	inner, ok := linkText(text)
	if !ok {
		return false
	}
	target, alias := cutLink(inner)
	return sameText(inner, w.bare) || sameText(alias, w.bare) || sameText(target, w.target) || sameText(target[strings.LastIndex(target, "/")+1:], w.target)
}

// sameText reports false for empty texts: a link such as [[#Heading]] has no target.
func sameText(a string, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	x, ok := plainNumber(a)
	y, too := plainNumber(b)
	return ok && too && x == y
}

func scalarText(name string, text string) string {
	text = strings.TrimSpace(text)
	if isTags(name) {
		text = strings.TrimPrefix(text, "#")
	}
	return text
}

func isTags(name string) bool {
	return strings.EqualFold(name, "tags") || strings.EqualFold(name, "tag")
}

// linkText returns what is in the brackets of a text that is one wikilink.
func linkText(text string) (string, bool) {
	inner, begins := strings.CutPrefix(text, "[[")
	inner, ends := strings.CutSuffix(inner, "]]")
	if !begins || !ends || strings.Contains(inner, "[[") || strings.Contains(inner, "]]") {
		return "", false
	}
	return strings.TrimSpace(inner), true
}

func cutLink(inner string) (target string, alias string) {
	target, alias, _ = strings.Cut(inner, "|")
	target, _, _ = strings.Cut(target, "#")
	return trimMarkdown(strings.TrimSpace(target)), strings.TrimSpace(alias)
}

func trimMarkdown(target string) string {
	if at := len(target) - len(".md"); at > 0 && strings.EqualFold(target[at:], ".md") {
		return target[:at]
	}
	return target
}

// has reports whether there is a property with this name that is not empty.
func (p Properties) has(name string) bool {
	for _, property := range p {
		if strings.EqualFold(strings.TrimSpace(property.name), name) && !property.value.empty() {
			return true
		}
	}
	return false
}
