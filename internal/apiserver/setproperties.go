package apiserver

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// propertyChange is what to do with the properties of a note.
type propertyChange struct {
	set    []askedValue // by name
	remove []string
}

// askedValue is a scalar, or with list any number of them.
type askedValue struct {
	name   string
	list   bool
	values []askedScalar
}

type askedScalar struct {
	text  string
	plain bool // a JSON number or boolean
}

func (c *propertyChange) asked(name string) *askedValue {
	for i := range c.set {
		if strings.EqualFold(c.set[i].name, strings.TrimSpace(name)) {
			return &c.set[i]
		}
	}
	return nil
}

func (c *propertyChange) removes(name string) bool {
	_, ok := c.removed(name)
	return ok
}

// removed returns the name in remove that stands for a property.
func (c *propertyChange) removed(name string) (string, bool) {
	at := slices.IndexFunc(c.remove, func(gone string) bool { return strings.EqualFold(gone, strings.TrimSpace(name)) })
	if at < 0 {
		return "", false
	}
	return c.remove[at], true
}

func newPropertyChange(set map[string]any, remove []string) (*propertyChange, error) {
	const nothing = "Nothing was changed. "
	out := &propertyChange{}
	if len(set) == 0 && len(remove) == 0 {
		return nil, errHTTP(http.StatusBadRequest, "set and remove are both empty", nothing+`Give at least one of them, such as "set": {"status": "done"} or "remove": ["rating"].`)
	}
	seen, size := map[string]bool{}, 0
	addName := func(name string) (string, error) {
		name = strings.TrimSpace(name)
		size += len(name) + 1
		if name == "" {
			return "", errHTTP(http.StatusBadRequest, "a property has no name", nothing+"Give the name of the property, such as status.")
		}
		for other := range seen {
			if strings.EqualFold(other, name) {
				return "", errHTTP(http.StatusBadRequest, fmt.Sprintf("the property %q is given twice", name), nothing+"Name each property once, in set or in remove. Letter case does not make a difference.")
			}
		}
		seen[name] = true
		return name, nil
	}
	if len(set)+len(remove) > maxConditions {
		return nil, errHTTP(http.StatusBadRequest, fmt.Sprintf("more than %d properties", maxConditions), nothing+"Change fewer at once.")
	}
	for name, value := range set {
		name, err := addName(name)
		if err != nil {
			return nil, err
		}
		asked := askedValue{name: name}
		values := []any{value}
		if list, ok := value.([]any); ok {
			asked.list, values = true, list
		}
		for _, value := range values {
			var scalar askedScalar
			switch value := value.(type) {
			case string:
				scalar.text = value
				if isTags(name) {
					scalar.text = strings.TrimPrefix(value, "#")
				}
			case bool:
				scalar = askedScalar{strconv.FormatBool(value), true}
			case float64:
				if math.Abs(value) >= 1<<53 {
					return nil, errHTTP(http.StatusBadRequest, fmt.Sprintf("the number for %q is too large to be exact", name), nothing+"Give it as a string.")
				}
				scalar = askedScalar{strconv.FormatFloat(value, 'f', -1, 64), true}
			case nil:
				return nil, errHTTP(http.StatusBadRequest, fmt.Sprintf("the value for %q is null", name), nothing+"To take a property out of the note, name it in remove.")
			default:
				return nil, errHTTP(http.StatusBadRequest, fmt.Sprintf("the value for %q is an object or a list in a list", name), nothing+"Give a string, a number, a boolean, or a list of these.")
			}
			size += len(scalar.text) + 1
			asked.values = append(asked.values, scalar)
		}
		out.set = append(out.set, asked)
	}
	for _, name := range remove {
		name, err := addName(name)
		if err != nil {
			return nil, err
		}
		out.remove = append(out.remove, name)
	}
	if size > maxFrontmatter {
		return nil, errTooManyProperties()
	}
	// The order in the request is not known: it is lost with the JSON object.
	slices.SortFunc(out.set, func(a, b askedValue) int { return strings.Compare(a.name, b.name) })
	return out, nil
}

func errTooManyProperties() error {
	return errHTTP(http.StatusBadRequest, fmt.Sprintf("the properties would be larger than %d KiB", maxFrontmatter>>10), "Nothing was changed. Put long text in the note itself.")
}

// errNothingToChange says that the note has all properties as they should be.
var errNothingToChange = errors.New("the properties are as asked already")

// apply returns the note with the change, and what is different in it. It never returns a
// note that verifyProperties has not seen.
func (c *propertyChange) apply(note []byte) ([]byte, []string, error) {
	if !utf8.Valid(note) {
		return nil, nil, errNotUTF8()
	}
	switch _, err := readProperties(bytes.NewReader(note)); {
	case errors.Is(err, errNotClosed):
		return nil, nil, refuseProperties(fmt.Sprintf("the note begins with a line ---, but no other line --- follows within %d KiB", maxFrontmatter>>10))
	case err != nil:
		return nil, nil, refuseProperties("the YAML of the properties is not valid")
	}
	out, err := editProperties(note, c)
	if err != nil {
		return nil, nil, err
	}
	changes, err := verifyProperties(note, out, c)
	if err != nil {
		return nil, nil, err
	}
	if bytes.Equal(note, out) {
		return nil, nil, errNothingToChange
	}
	return out, changes, nil
}

// refuseProperties is for a note in which a change of the text is not certain to be right.
func refuseProperties(why string) error {
	return errHTTP(http.StatusConflict, why, "Nothing was changed. This cannot be done without a risk for the rest of the properties. GET the note, and change its text with POST /api/edit/<path>.").
		tools("", "Nothing was changed. This tool only makes changes that cannot damage the other properties. Use read_note, and change the text with edit_note.")
}

// verifyProperties compares a note before and after a change of its properties. It does not
// rely on anything that editProperties has found out: a mistake there must not reach the
// vault.
func verifyProperties(before []byte, after []byte, change *propertyChange) (changes []string, err error) {
	wrong := func(what string) error {
		return errHTTP(http.StatusInternalServerError, "the change of the properties was not made, because its result was wrong: "+what, "The note was left as it was. GET the note, and change its text with POST /api/edit/<path>.").
			tools("", "The note was left as it was. Use read_note, and change the text with edit_note.")
	}
	mark, _, body := splitNote(before)
	newMark, isThere, newBody := splitNote(after)
	if !bytes.Equal(mark, newMark) || !bytes.Equal(body, newBody) {
		return nil, wrong("the text of the note is different")
	}
	if !isThere && !bytes.Equal(before, after) {
		return nil, wrong("the properties are gone")
	}
	old, err := readProperties(bytes.NewReader(before))
	if err != nil {
		return nil, wrong("the properties were not valid")
	}
	now, err := readProperties(bytes.NewReader(after))
	if errors.Is(err, errNotClosed) {
		return nil, errTooManyProperties()
	} else if err != nil {
		return nil, wrong("the properties are not valid")
	}
	found, gone := map[string]bool{}, map[string]bool{}
	for _, property := range old {
		if name, remove := change.removed(property.name); remove {
			if gone[name] {
				return nil, wrong(fmt.Sprintf("%q stands for more than one property", name))
			}
			gone[name] = true
			changes = append(changes, inlineText(property.name, false)+": removed")
			continue
		}
		if len(now) == 0 || now[0].name != property.name {
			return nil, wrong(fmt.Sprintf("%q is not in its place", property.name))
		}
		same := reflect.DeepEqual(property.value, now[0].value)
		if asked := change.asked(property.name); asked != nil {
			if !asked.is(now[0].value) || found[asked.name] {
				return nil, wrong(fmt.Sprintf("%q does not have the new value", property.name))
			}
			found[asked.name] = true
			if !same {
				changes = append(changes, inlineText(property.name, false)+": "+shortValue(property.value)+" -> "+shortValue(now[0].value))
			}
		} else if !same {
			return nil, wrong(fmt.Sprintf("%q has another value", property.name))
		}
		now = now[1:]
	}
	for _, property := range now {
		asked := change.asked(property.name)
		if asked == nil || asked.name != property.name || found[asked.name] || !asked.is(property.value) || !asked.list && !asked.values[0].hasType(property.value) {
			return nil, wrong(fmt.Sprintf("%q was not asked for", property.name))
		}
		found[asked.name] = true
		changes = append(changes, inlineText(property.name, false)+": added "+shortValue(property.value))
	}
	if len(found) != len(change.set) {
		return nil, wrong("a property is missing")
	}
	return changes, nil
}

// is reports whether a property has the value, as text: the quotes in the note stay, so
// the number 5 can be "5" there.
func (a *askedValue) is(value propertyValue) bool {
	if !a.list {
		return value.list == nil && value.object == nil && value.scalar != nil && value.text == a.values[0].text
	}
	return value.list != nil && slices.EqualFunc(a.values, value.list, func(asked askedScalar, element propertyValue) bool {
		return element.list == nil && element.object == nil && element.scalar != nil && element.text == asked.text
	})
}

func (a askedScalar) hasType(value propertyValue) bool {
	_, isText := value.scalar.(string)
	return isText != a.plain
}

func shortValue(value propertyValue) string {
	const most = 100
	text := value.inline(false)
	if text == "" {
		return "(empty)"
	}
	if runes := []rune(text); len(runes) > most {
		return string(runes[:most]) + "\u2026"
	}
	return text
}

var propertiesPattern = regexp.MustCompile(`^---\r?\n(?:[^\n]*\n)*?---(?:\r?\n|$)`)

// splitNote returns the byte order mark, whether there is a place for properties, and what
// follows that.
func splitNote(note []byte) (mark []byte, isThere bool, body []byte) {
	body = bytes.TrimPrefix(note, []byte("\ufeff"))
	mark = note[:len(note)-len(body)]
	if found := propertiesPattern.Find(body); found != nil {
		return mark, true, body[len(found):]
	}
	return mark, false, body
}

// propertyEditor changes the text between the lines ---. It never writes YAML again that is
// there already: it finds the bytes of a value from the position of its node, and replaces
// only these. If that is not certain, it refuses.
type propertyEditor struct {
	text  string
	lines []int // where each line starts, and the end of the text
	nl    string
	edits []textEdit
}

// textEdit puts text in the place of the bytes from start to end.
type textEdit struct {
	start, end int
	text       string
}

// editProperties returns the note with the change. readProperties has accepted the note.
func editProperties(note []byte, change *propertyChange) ([]byte, error) {
	all := string(note)
	begin := len(all) - len(strings.TrimPrefix(all, "\ufeff"))
	e := &propertyEditor{nl: "\n"}
	first, _, _ := strings.Cut(all[begin:], "\n")
	if strings.HasSuffix(first, "\r") {
		e.nl = "\r\n"
	}
	if strings.TrimSuffix(first, "\r") != "---" {
		if len(change.set) == 0 {
			return note, nil
		}
		block := "---" + e.nl
		for i := range change.set {
			block += e.newProperty("", &change.set[i])
		}
		return []byte(all[:begin] + block + "---" + e.nl + all[begin:]), nil
	}
	begin += len(first) + 1
	end := begin
	for {
		line, _, _ := strings.Cut(all[end:], "\n")
		if strings.TrimSuffix(line, "\r") == "---" {
			break
		}
		end += len(line) + 1
	}
	e.text = all[begin:end]
	if err := e.run(change); err != nil {
		return nil, err
	}
	text, err := e.result()
	return []byte(all[:begin] + text + all[end:]), err
}

func (e *propertyEditor) run(change *propertyChange) error {
	// The YAML package counts more characters as line breaks than the rest of the world.
	if strings.ContainsAny(strings.ReplaceAll(e.text, "\r\n", "\n"), "\r\u0085\u2028\u2029") {
		return refuseProperties("the properties have unusual line breaks")
	}
	e.lines = []int{0}
	for i := range len(e.text) {
		if e.text[i] == '\n' {
			e.lines = append(e.lines, i+1)
		}
	}
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(e.text), &document); err != nil {
		return refuseProperties("the YAML of the properties is not valid")
	}
	var content []*yaml.Node
	if len(document.Content) != 0 {
		if document.Content[0].Style&yaml.FlowStyle != 0 {
			return refuseProperties("the properties are written as {name: value}")
		}
		content = document.Content[0].Content
	}
	if hasAnchors(&document) {
		return refuseProperties("the properties have a YAML anchor or alias (& or *)")
	}
	there := map[string]bool{}
	indent := ""
	for i := 0; i+1 < len(content); i += 2 {
		key, value := content[i], content[i+1]
		if i == 0 {
			indent = strings.Repeat(" ", key.Column-1)
		}
		if key.Kind != yaml.ScalarNode {
			continue
		}
		asked := change.asked(key.Value)
		name, remove := change.removed(key.Value)
		if asked == nil && !remove {
			continue
		}
		// The name in the request, which is found in the same way as the property.
		if asked != nil {
			name = asked.name
		}
		if there[name] {
			return refuseProperties(fmt.Sprintf("the property %q is there more than once, in different letter case", key.Value))
		}
		there[name] = true
		current, err := e.find(key, value)
		if err != nil {
			return err
		}
		if remove {
			e.replace(e.lines[key.Line-1], e.lines[current.lastLine], "")
		} else {
			e.change(current, asked)
		}
	}
	for i := range change.set {
		if asked := &change.set[i]; !there[asked.name] {
			e.replace(len(e.text), len(e.text), e.newProperty(indent, asked))
		}
	}
	return nil
}

func hasAnchors(node *yaml.Node) bool {
	return node.Kind == yaml.AliasNode || node.Anchor != "" || slices.ContainsFunc(node.Content, hasAnchors)
}

func (e *propertyEditor) replace(start int, end int, text string) {
	e.edits = append(e.edits, textEdit{start, end, text})
}

func (e *propertyEditor) result() (string, error) {
	slices.SortStableFunc(e.edits, func(a, b textEdit) int { return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end)) })
	var out strings.Builder
	at := 0
	for _, edit := range e.edits {
		if edit.start < at {
			return "", refuseProperties("the places to change overlap")
		}
		out.WriteString(e.text[at:edit.start])
		out.WriteString(edit.text)
		at = edit.end
	}
	out.WriteString(e.text[at:])
	return out.String(), nil
}

// span is the place of something in the text.
type span struct {
	start, end int
}

// foundProperty is a property with a value that can be changed.
type foundProperty struct {
	indent   string
	colon    int // after it
	keyLine  int // from 1, as in the nodes
	lastLine int
	value    span // without a list in lines
	style    yaml.Style
	hasStyle bool // all values have style
	node     *yaml.Node
	list     *yaml.Node // the same if it is a list
	items    []span     // of list
}

// offset returns the place of a node. Its column counts characters.
func (e *propertyEditor) offset(node *yaml.Node) (int, error) {
	if node.Line >= 1 && node.Line < len(e.lines) {
		line := e.text[e.lines[node.Line-1]:e.lines[node.Line]]
		column := 1
		for at := range line {
			if column == node.Column {
				return e.lines[node.Line-1] + at, nil
			}
			column++
		}
	}
	return 0, refuseProperties("the place of a property cannot be determined")
}

// scalar returns the place of a scalar, which has to be on one line.
func (e *propertyEditor) scalar(node *yaml.Node) (span, error) {
	start, err := e.offset(node)
	if err != nil {
		return span{}, err
	}
	rest := strings.TrimRight(e.text[start:e.lines[node.Line]], "\r\n")
	length := -1
	switch node.Style {
	case 0:
		if strings.HasPrefix(rest, node.Value) && !strings.Contains(node.Value, "\n") {
			length = len(node.Value)
		}
	case yaml.SingleQuotedStyle:
		for at := 1; at < len(rest); at++ {
			if rest[at] != '\'' {
				continue
			}
			if at+1 == len(rest) || rest[at+1] != '\'' {
				length = at + 1
				break
			}
			at++
		}
	case yaml.DoubleQuotedStyle:
		for at := 1; at < len(rest); at++ {
			if rest[at] == '\\' {
				at++
			} else if rest[at] == '"' {
				length = at + 1
				break
			}
		}
	case yaml.LiteralStyle, yaml.FoldedStyle:
	default:
		return span{}, refuseProperties("the property has a YAML tag (!)")
	}
	if length < 0 {
		return span{}, refuseProperties("the value of the property is on more than one line")
	}
	return span{start, start + length}, nil
}

// endsLine reports whether nothing but a comment follows on the line.
func (e *propertyEditor) endsLine(at int, line int) bool {
	rest := strings.TrimRight(e.text[at:e.lines[line]], "\r\n")
	comment := strings.TrimLeft(rest, " \t")
	return comment == "" || comment[0] == '#' && len(comment) < len(rest)
}

func (e *propertyEditor) lineStart(line int, at int) string { return e.text[e.lines[line-1]:at] }

var (
	itemPattern      = regexp.MustCompile(`^ *-[ \t]*$`)
	separatorPattern = regexp.MustCompile(`^[ \t]*,[ \t]*$`)
)

// find returns where a property is, or an error if it cannot be changed.
func (e *propertyEditor) find(key *yaml.Node, value *yaml.Node) (*foundProperty, error) {
	name, err := e.scalar(key)
	if err != nil {
		return nil, err
	}
	out := &foundProperty{indent: e.lineStart(key.Line, name.start), keyLine: key.Line, lastLine: key.Line, node: value}
	rest := e.text[name.end:e.lines[key.Line]]
	out.colon = name.end + len(rest) - len(strings.TrimLeft(rest, " \t")) + 1
	if strings.Trim(out.indent, " ") != "" || out.colon > len(e.text) || e.text[out.colon-1] != ':' {
		return nil, refuseProperties(fmt.Sprintf("the property %q is written in an unusual way", key.Value))
	}
	unusual := refuseProperties(fmt.Sprintf("the value of the property %q is on more than one line", key.Value))
	block := value.Kind == yaml.SequenceNode && value.Style&yaml.FlowStyle == 0
	switch {
	case value.Style&yaml.TaggedStyle != 0:
		return nil, refuseProperties(fmt.Sprintf("the property %q has a YAML tag (!)", key.Value))
	case value.Kind == yaml.MappingNode:
		return nil, refuseProperties(fmt.Sprintf("the property %q has properties of its own", key.Value))
	case !block && value.Line != key.Line:
		return nil, unusual
	case value.Kind == yaml.ScalarNode:
		if out.value, err = e.scalar(value); err != nil {
			return nil, err
		}
		if out.value.start < out.colon || !e.endsLine(out.value.end, value.Line) {
			return nil, unusual
		}
		out.style, out.hasStyle = commonStyle(value)
		return out, nil
	}

	out.list = value
	for _, item := range value.Content {
		if item.Kind != yaml.ScalarNode {
			return nil, refuseProperties(fmt.Sprintf("the property %q is a list with more than simple values, such as [[a link]] without quotes", key.Value))
		}
		place, err := e.scalar(item)
		if err != nil {
			return nil, err
		}
		if block && (item.Line <= out.lastLine || !itemPattern.MatchString(e.lineStart(item.Line, place.start)) || !e.endsLine(place.end, item.Line)) || !block && item.Line != key.Line {
			return nil, unusual
		}
		out.lastLine = item.Line
		out.items = append(out.items, place)
	}
	out.style, out.hasStyle = commonStyle(value.Content...)
	if block {
		if !e.endsLine(out.colon, key.Line) {
			return nil, unusual
		}
		return out, nil
	}
	if out.value.start, err = e.offset(value); err != nil {
		return nil, err
	}
	end := out.value.start + 1
	if len(out.items) != 0 {
		end = out.items[len(out.items)-1].end
	}
	rest = strings.TrimLeft(e.text[end:e.lines[key.Line]], " \t")
	if len(out.items) != 0 {
		rest = strings.TrimLeft(strings.TrimPrefix(rest, ","), " \t")
	}
	out.value.end = e.lines[key.Line] - len(rest) + 1
	if e.text[out.value.start] != '[' || !strings.HasPrefix(rest, "]") || !e.endsLine(out.value.end, key.Line) {
		return nil, unusual
	}
	return out, nil
}

// commonStyle returns the quotes that all values have. Nothing, which is null, has none.
func commonStyle(nodes ...*yaml.Node) (yaml.Style, bool) {
	if len(nodes) == 0 {
		return 0, false
	}
	for _, node := range nodes {
		if node.Style != nodes[0].Style || node.ShortTag() == "!!null" {
			return 0, false
		}
	}
	return nodes[0].Style, true
}

func isScalar(node *yaml.Node, asked askedScalar) bool {
	return node.ShortTag() != "!!null" && node.Value == asked.text
}

func (e *propertyEditor) change(current *foundProperty, asked *askedValue) {
	block := current.list != nil && current.list.Style&yaml.FlowStyle == 0
	write := func(value askedScalar, inList bool) string {
		return writeScalar(value, current.style, current.hasStyle, inList)
	}
	if asked.list && len(asked.values) != 0 {
		switch {
		case block:
			e.changeLines(current, asked.values)
		case current.list != nil:
			e.changeInline(current, asked.values)
		default:
			e.replace(current.colon, max(current.colon, current.value.end), "")
			after := e.lines[current.keyLine]
			for _, value := range asked.values {
				e.replace(after, after, current.indent+"  - "+write(value, false)+e.nl)
			}
		}
		return
	}

	text := "[]"
	switch {
	case !asked.list:
		text = write(asked.values[0], false)
	case current.list != nil && len(current.items) == 0:
		return
	}
	switch {
	case block:
		e.replace(current.colon, current.colon, " "+text)
		for _, item := range current.list.Content {
			e.replace(e.lines[item.Line-1], e.lines[item.Line], "")
		}
	case current.value.start == current.value.end:
		e.replace(current.colon, current.colon, " "+text)
	case !asked.list && current.list == nil && isScalar(current.node, asked.values[0]):
	default:
		e.replace(current.value.start, current.value.end, text)
	}
}

// matchItems returns for each value the item that has it already, or -1. The items keep
// their order.
func matchItems(items []*yaml.Node, values []askedScalar) []int {
	out := make([]int, len(values))
	first, ends := 0, 0
	for first < min(len(items), len(values)) && isScalar(items[first], values[first]) {
		out[first] = first
		first++
	}
	for ends < min(len(items), len(values))-first && isScalar(items[len(items)-1-ends], values[len(values)-1-ends]) {
		ends++
		out[len(values)-ends] = len(items) - ends
	}
	next := first
	for i := first; i < len(values)-ends; i++ {
		out[i] = -1
		if at := slices.IndexFunc(items[next:len(items)-ends], func(item *yaml.Node) bool { return isScalar(item, values[i]) }); at >= 0 {
			out[i] = next + at
			next += at + 1
		}
	}
	return out
}

// changeLines keeps the lines of the items that stay, and all comments between them.
func (e *propertyEditor) changeLines(current *foundProperty, values []askedScalar) {
	items := current.list.Content
	prefix := e.lineStart(items[0].Line, current.items[0].start)
	if strings.HasSuffix(prefix, "-") {
		prefix += " "
	}
	write := func(value askedScalar) string { return writeScalar(value, current.style, current.hasStyle, false) }
	matches := matchItems(items, values)
	next := 0 // the first item that is not dealt with
	for i, value := range values {
		if matches[i] >= 0 {
			for ; next < matches[i]; next++ {
				e.replace(e.lines[items[next].Line-1], e.lines[items[next].Line], "")
			}
			next++
			continue
		}
		limit := len(items) // of the items before the next match
		if at := slices.IndexFunc(matches[i:], func(match int) bool { return match >= 0 }); at >= 0 {
			limit = matches[i+at]
		}
		if next < limit { // in the place of another one, with the comment after that
			place, text := current.items[next], write(value)
			if place.start == place.end && strings.HasSuffix(e.text[:place.start], "-") {
				text = " " + text
			}
			e.replace(place.start, place.end, text)
			next++
			continue
		}
		at := e.lines[items[0].Line-1]
		if next > 0 {
			at = e.lines[items[next-1].Line]
		}
		e.replace(at, at, prefix+write(value)+e.nl)
	}
	for ; next < len(items); next++ {
		e.replace(e.lines[items[next].Line-1], e.lines[items[next].Line], "")
	}
}

// changeInline keeps the items that stay as they are written, and the spaces of the list.
func (e *propertyEditor) changeInline(current *foundProperty, values []askedScalar) {
	matches := matchItems(current.list.Content, values)
	if len(values) == len(current.items) && !slices.Contains(matches, -1) {
		return
	}
	open, separator, closing := "", ", ", ""
	if count := len(current.items); count != 0 {
		open = e.text[current.value.start+1 : current.items[0].start]
		closing = e.text[current.items[count-1].end : current.value.end-1]
		if rest, comma := strings.CutPrefix(strings.TrimLeft(closing, " \t"), ","); comma {
			closing = rest
		}
		if count > 1 {
			if between := e.text[current.items[0].end:current.items[1].start]; separatorPattern.MatchString(between) {
				separator = between
			}
		}
	}
	var parts []string
	for i, value := range values {
		if at := matches[i]; at >= 0 {
			parts = append(parts, e.text[current.items[at].start:current.items[at].end])
		} else {
			parts = append(parts, writeScalar(value, current.style, current.hasStyle, true))
		}
	}
	e.replace(current.value.start, current.value.end, "["+open+strings.Join(parts, separator)+closing+"]")
}

// newProperty returns complete lines.
func (e *propertyEditor) newProperty(indent string, asked *askedValue) string {
	name := askedScalar{text: asked.name}
	out := indent + quoteDouble(asked.name) + ":"
	if tag, ok := plainTag(asked.name, "", ": x"); ok && !needsQuotes(name, tag) {
		out = indent + asked.name + ":"
	}
	switch {
	case !asked.list:
		return out + " " + writeScalar(asked.values[0], 0, false, false) + e.nl
	case len(asked.values) == 0:
		return out + " []" + e.nl
	}
	out += e.nl
	for _, value := range asked.values {
		out += indent + "  - " + writeScalar(value, 0, false, false) + e.nl
	}
	return out
}

// writeScalar returns a value in the style of the one before, if that is possible, or else
// with double quotes if it needs any.
func writeScalar(value askedScalar, style yaml.Style, hasStyle bool, inline bool) string {
	before, after := "k: ", ""
	if inline {
		before, after = "k: [", "]"
	}
	tag, plain := plainTag(value.text, before, after)
	if inline && strings.ContainsAny(value.text, ",[]{}") {
		plain = false
	}
	switch {
	case hasStyle && style == yaml.DoubleQuotedStyle:
		return quoteDouble(value.text)
	case hasStyle && style == yaml.SingleQuotedStyle && !strings.ContainsFunc(value.text, notPrintable):
		return "'" + strings.ReplaceAll(value.text, "'", "''") + "'"
	case hasStyle && style == 0 && plain && tag != "!!null" && tag != "!!merge",
		plain && !needsQuotes(value, tag):
		return value.text
	}
	return quoteDouble(value.text)
}

// needsQuotes reports whether a text would be read as something else.
func needsQuotes(value askedScalar, tag string) bool {
	return !value.plain && tag != "!!str" && tag != "!!timestamp"
}

// plainTag returns what YAML takes a text without quotes for, or false if that is not
// possible. before and after are around it.
func plainTag(text string, before string, after string) (tag string, ok bool) {
	if text == "" || strings.ContainsAny(text[:1], "#,[]{}&*!|>'\"%@` \t") || strings.HasSuffix(text, ":") || strings.HasSuffix(text, " ") || strings.ContainsFunc(text, notPrintable) {
		return "", false
	}
	for _, part := range []string{": ", ":\t", " #", "\t#"} {
		if strings.Contains(text, part) {
			return "", false
		}
	}
	for _, start := range []string{"-", "?", ":"} {
		if text == start || strings.HasPrefix(text, start+" ") || strings.HasPrefix(text, start+"\t") {
			return "", false
		}
	}
	// This knows all other rules.
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(before+text+after), &document); err != nil || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode || len(document.Content[0].Content) != 2 {
		return "", false
	}
	node := document.Content[0].Content[1]
	if before == "" {
		node = document.Content[0].Content[0]
	} else if node.Kind == yaml.SequenceNode && len(node.Content) == 1 {
		node = node.Content[0]
	}
	return node.ShortTag(), node.Kind == yaml.ScalarNode && node.Style == 0 && node.Value == text
}

// notPrintable is for characters that YAML only has as an escape in double quotes, and for
// line breaks and tabs.
func notPrintable(c rune) bool {
	return c < 0x20 || c >= 0x7f && c < 0xa0 || c == '\u2028' || c == '\u2029' || c == '\ufeff' || c == '\ufffe' || c == '\uffff'
}

func quoteDouble(text string) string {
	var out strings.Builder
	out.WriteByte('"')
	for _, c := range text {
		switch {
		case c == '"' || c == '\\':
			out.WriteByte('\\')
			out.WriteRune(c)
		case c == '\n':
			out.WriteString(`\n`)
		case c == '\t':
			out.WriteString(`\t`)
		case notPrintable(c):
			fmt.Fprintf(&out, `\u%04x`, c)
		default:
			out.WriteRune(c)
		}
	}
	out.WriteByte('"')
	return out.String()
}

const setUsage = `Send JSON such as {"path": "books/a.md", "set": {"status": "done", "tags": ["book"]}, "remove": ["rating"]}.`

func (s *Server) handleSetProperties(w http.ResponseWriter, r *http.Request) {
	if params := newParams(r); params.err != nil {
		writeHTTPError(w, params.err)
		return
	}
	body, err := readBody(w, r)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	var request struct {
		Path   string         `json:"path"`
		Set    map[string]any `json:"set"`
		Remove []string       `json:"remove"`
	}
	if !utf8.Valid(body) {
		writeError(w, http.StatusBadRequest, "the request body is not valid UTF-8", setUsage)
		return
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error(), setUsage)
		return
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid request body: more than one JSON value", setUsage)
		return
	}
	if err := checkEscapes(body); err != nil {
		writeHTTPError(w, err)
		return
	}
	result, changes, err := s.manager.SetProperties(r.Context(), request.Path, request.Set, request.Remove, r.Header.Get("If-Match"))
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	payload := map[string]any{"path": result.Path, "changes": append([]string{}, changes...)}
	if result.Merged {
		payload["merged_with_concurrent_change"] = true
	}
	writeStored(w, result.PutResult, payload)
}

// SetProperties changes properties of a note, and nothing else in it. changes says what is
// different now, and is empty if nothing had to be stored. ifMatch is optional.
func (m *Manager) SetProperties(ctx context.Context, vaultPath string, set map[string]any, remove []string, ifMatch string) (result EditResult, changes []string, err error) {
	vaultPath, err = m.changePath(vaultPath)
	if err != nil {
		return EditResult{}, nil, err
	}
	if !strings.EqualFold(path.Ext(vaultPath), ".md") {
		return EditResult{}, nil, errHTTP(http.StatusBadRequest, "only .md files have properties", "Nothing was changed. Give the path of a note, with .md at the end.")
	}
	change, err := newPropertyChange(set, remove)
	if err != nil {
		return EditResult{}, nil, err
	}
	m.logAction("set_properties_start", "path", vaultPath, "set", len(change.set), "remove", len(change.remove), "has_if_match", strings.TrimSpace(ifMatch) != "")
	result, err = m.runEdit(ctx, vaultPath, textChange{
		operation: "set_properties",
		apply: func(body []byte) ([]byte, error) {
			out, made, err := change.apply(body)
			if err == nil {
				changes = made
			}
			return out, err
		},
	}, EditOptions{IfMatch: ifMatch})
	switch {
	case errors.Is(err, os.ErrNotExist):
		err = errHTTP(http.StatusNotFound, "path does not exist", "Nothing was changed. Look for the note with GET /api/list?ignore_case=true&regexp=<part of the name>; letter case matters in paths. To create a note, use PUT /api/notes/<path>, with the properties in its text.").
			tools("", "Nothing was changed. Look for the note with find_notes; letter case matters in paths. To create a note, use create_note, with the properties in its text.")
	case result.Unchanged:
		changes = nil
	}
	return result, changes, err
}
