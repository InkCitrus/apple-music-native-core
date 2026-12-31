package lyrics

import (
	"encoding/xml"
	"errors"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
)

// ParseTimestamp parses an Apple TTML clock or offset timestamp into
// milliseconds. Supported forms include "12.5s", "12500ms", "00:12.500",
// "01:02:03.250" and a bare number of seconds.
func ParseTimestamp(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	lower := strings.ToLower(s)
	if strings.HasSuffix(lower, "ms") {
		v, err := strconv.ParseFloat(strings.TrimSpace(s[:len(s)-2]), 64)
		if err != nil {
			return 0, false
		}
		return roundedMillis(v, 1)
	}
	if strings.HasSuffix(lower, "s") {
		v, err := strconv.ParseFloat(strings.TrimSpace(s[:len(s)-1]), 64)
		if err != nil {
			return 0, false
		}
		return roundedMillis(v, 1000)
	}
	if strings.HasSuffix(lower, "m") {
		v, err := strconv.ParseFloat(strings.TrimSpace(s[:len(s)-1]), 64)
		if err != nil {
			return 0, false
		}
		return roundedMillis(v, 60*1000)
	}
	if strings.HasSuffix(lower, "h") {
		v, err := strconv.ParseFloat(strings.TrimSpace(s[:len(s)-1]), 64)
		if err != nil {
			return 0, false
		}
		return roundedMillis(v, 3600*1000)
	}
	parts := strings.Split(s, ":")
	switch len(parts) {
	case 1:
		v, err := strconv.ParseFloat(parts[0], 64)
		if err != nil {
			return 0, false
		}
		return roundedMillis(v, 1000)
	case 2, 3:
		var total float64
		for i, part := range parts {
			v, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
			if err != nil {
				return 0, false
			}
			remaining := len(parts) - 1 - i
			switch remaining {
			case 2:
				total += v * 3600
			case 1:
				total += v * 60
			default:
				total += v
			}
		}
		return roundedMillis(total, 1000)
	default:
		return 0, false
	}
}

func roundedMillis(value, scale float64) (int64, bool) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0, false
	}
	ms := math.Round(value * scale)
	if math.IsNaN(ms) || math.IsInf(ms, 0) || ms < 0 || ms > float64(math.MaxInt64) {
		return 0, false
	}
	return int64(ms), true
}

type xmlNode struct {
	name     xml.Name
	attrs    []xml.Attr
	children []*xmlNode
	text     string
}

func (n *xmlNode) isText() bool { return n.name.Local == "" }

func parseXMLDocument(ttml string) (*xmlNode, error) {
	decoder := xml.NewDecoder(strings.NewReader(ttml))
	root := &xmlNode{name: xml.Name{Local: "#document"}}
	stack := []*xmlNode{root}
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := token.(type) {
		case xml.StartElement:
			node := &xmlNode{name: t.Name, attrs: append([]xml.Attr(nil), t.Attr...)}
			parent := stack[len(stack)-1]
			parent.children = append(parent.children, node)
			stack = append(stack, node)
		case xml.EndElement:
			if len(stack) == 1 {
				return nil, errors.New("unexpected closing element")
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(t) == 0 {
				continue
			}
			parent := stack[len(stack)-1]
			parent.children = append(parent.children, &xmlNode{text: string(t)})
		}
	}
	if len(stack) != 1 {
		return nil, errors.New("unclosed element")
	}
	return root, nil
}

func attribute(n *xmlNode, local string) (string, bool) {
	for _, a := range n.attrs {
		if strings.EqualFold(a.Name.Local, local) {
			return a.Value, true
		}
	}
	return "", false
}

func nodeRole(n *xmlNode) string {
	value, ok := attribute(n, "role")
	if !ok {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(value))
}

func isTranslationRole(role string) bool { return role == "x-translation" }

func isAuxiliaryRole(role string) bool {
	return role == "x-translation" || role == "x-transliteration" || role == "x-romanization"
}

func collapseWhitespace(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func contentText(root *xmlNode, skip func(*xmlNode) bool) string {
	var b strings.Builder
	var walk func(*xmlNode)
	walk = func(n *xmlNode) {
		if n.isText() {
			b.WriteString(n.text)
			return
		}
		if skip != nil && skip(n) {
			return
		}
		if strings.EqualFold(n.name.Local, "br") {
			b.WriteByte(' ')
			return
		}
		for _, child := range n.children {
			walk(child)
		}
	}
	walk(root)
	return b.String()
}

func collectKeyedTranslations(root *xmlNode, translations map[string]string) {
	var collectFromTranslation func(*xmlNode)
	collectFromTranslation = func(n *xmlNode) {
		if n.isText() {
			return
		}
		if strings.EqualFold(n.name.Local, "text") {
			key, ok := attribute(n, "for")
			key = strings.TrimSpace(key)
			if ok && key != "" {
				value := collapseWhitespace(contentText(n, nil))
				if value != "" {
					if _, exists := translations[key]; !exists {
						translations[key] = value
					}
				}
			}
		}
		for _, child := range n.children {
			collectFromTranslation(child)
		}
	}
	var walk func(*xmlNode)
	walk = func(n *xmlNode) {
		if n.isText() {
			return
		}
		if strings.EqualFold(n.name.Local, "translation") {
			collectFromTranslation(n)
			return
		}
		for _, child := range n.children {
			walk(child)
		}
	}
	walk(root)
}

func inlineTranslations(p *xmlNode) (translation, transliteration string) {
	var walk func(*xmlNode)
	walk = func(n *xmlNode) {
		if n.isText() {
			return
		}
		if strings.EqualFold(n.name.Local, "span") {
			switch role := nodeRole(n); {
			case isTranslationRole(role):
				if value := collapseWhitespace(contentText(n, nil)); value != "" {
					translation = value
				}
				return
			case role == "x-transliteration" || role == "x-romanization":
				if value := collapseWhitespace(contentText(n, nil)); value != "" {
					transliteration = value
				}
				return
			}
		}
		for _, child := range n.children {
			walk(child)
		}
	}
	walk(p)
	return translation, transliteration
}

func nodeTiming(n *xmlNode) (start, end int64, hasStart, hasEnd bool) {
	if raw, ok := attribute(n, "begin"); ok {
		if value, valid := ParseTimestamp(raw); valid {
			start, hasStart = value, true
		}
	}
	if raw, ok := attribute(n, "end"); ok {
		if value, valid := ParseTimestamp(raw); valid {
			end, hasEnd = value, true
		}
	}
	if !hasEnd && hasStart {
		if raw, ok := attribute(n, "dur"); ok {
			if value, valid := ParseTimestamp(raw); valid {
				end, hasEnd = start+value, true
			}
		}
	}
	return start, end, hasStart, hasEnd
}

func hasNestedTimedSpan(n *xmlNode) bool {
	for _, child := range n.children {
		if child.isText() {
			continue
		}
		if strings.EqualFold(child.name.Local, "span") {
			if _, _, hasStart, _ := nodeTiming(child); hasStart {
				return true
			}
		}
		if hasNestedTimedSpan(child) {
			return true
		}
	}
	return false
}

type parsedWord struct {
	word   Word
	hasEnd bool
}

func extractWords(p *xmlNode, lineEnd int64) []Word {
	raw := make([]parsedWord, 0)
	appendSpace := func() {
		if len(raw) == 0 {
			return
		}
		last := &raw[len(raw)-1].word
		if last.Text != "" && !strings.HasSuffix(last.Text, " ") {
			last.Text += " "
		}
	}
	var walk func(*xmlNode, bool)
	walk = func(n *xmlNode, background bool) {
		if n.isText() {
			if n.text == "" {
				return
			}
			if strings.TrimSpace(n.text) == "" {
				appendSpace()
				return
			}
			if len(raw) > 0 {
				last := &raw[len(raw)-1].word
				extra := collapseWhitespace(n.text)
				leading := len(n.text) > 0 && strings.TrimSpace(n.text[:1]) == ""
				if leading && !strings.HasSuffix(last.Text, " ") {
					last.Text += " "
				}
				last.Text += extra
			}
			return
		}
		local := strings.ToLower(n.name.Local)
		if local == "br" {
			appendSpace()
			return
		}
		role := nodeRole(n)
		if isAuxiliaryRole(role) {
			return
		}
		childBackground := background || role == "x-bg"
		if local == "span" {
			start, end, hasStart, hasEnd := nodeTiming(n)
			if hasStart && !hasNestedTimedSpan(n) {
				text := collapseWhitespace(contentText(n, func(child *xmlNode) bool {
					return isAuxiliaryRole(nodeRole(child))
				}))
				if text != "" {
					word := Word{Start: start, End: end, Text: text}
					if childBackground {
						word.Role = "background"
					}
					raw = append(raw, parsedWord{word: word, hasEnd: hasEnd})
				}
				return
			}
			for _, child := range n.children {
				walk(child, childBackground)
			}
			return
		}
		for _, child := range n.children {
			walk(child, childBackground)
		}
	}
	for _, child := range p.children {
		walk(child, false)
	}
	if len(raw) == 0 {
		return nil
	}
	raw[len(raw)-1].word.Text = strings.TrimRight(raw[len(raw)-1].word.Text, " ")
	words := make([]Word, 0, len(raw))
	for i := range raw {
		word := raw[i].word
		if !raw[i].hasEnd || word.End < word.Start {
			end := int64(0)
			for j := i + 1; j < len(raw); j++ {
				if raw[j].word.Start > word.Start {
					end = raw[j].word.Start
					break
				}
			}
			if end <= word.Start && lineEnd > word.Start {
				end = lineEnd
			}
			if end <= word.Start {
				end = word.Start
			}
			word.End = end
		}
		words = append(words, word)
	}
	return words
}

func parseLine(p *xmlNode, keyed map[string]string) (Line, bool) {
	rawStart, ok := attribute(p, "begin")
	if !ok {
		return Line{}, false
	}
	start, ok := ParseTimestamp(rawStart)
	if !ok {
		return Line{}, false
	}
	_, end, _, hasEnd := nodeTiming(p)
	if !hasEnd || end < start {
		end = 0
	}
	key, _ := attribute(p, "key")
	key = strings.TrimSpace(key)

	translation, transliteration := inlineTranslations(p)
	if translation == "" && key != "" {
		translation = keyed[key]
	}
	text := collapseWhitespace(contentText(p, func(n *xmlNode) bool {
		return isAuxiliaryRole(nodeRole(n))
	}))
	words := extractWords(p, end)
	if text == "" && len(words) > 0 {
		var b strings.Builder
		for _, word := range words {
			b.WriteString(word.Text)
		}
		text = collapseWhitespace(b.String())
	}
	if text == "" && len(words) == 0 {
		return Line{}, false
	}
	return Line{
		Start:           start,
		End:             end,
		Text:            text,
		Translation:     translation,
		Transliteration: transliteration,
		Words:           words,
	}, true
}

// ParseTTML parses Apple Music TTML syllable lyrics into timed lines, words and
// translations. Timestamps are converted to milliseconds. Malformed XML returns
// an error; valid TTML without lyric lines returns an empty result.
func ParseTTML(ttml string) (Lyrics, error) {
	result := Lyrics{Lines: []Line{}}
	if strings.TrimSpace(ttml) == "" {
		return result, nil
	}
	root, err := parseXMLDocument(ttml)
	if err != nil {
		return result, errors.New("invalid TTML")
	}
	keyed := map[string]string{}
	collectKeyedTranslations(root, keyed)
	lines := make([]Line, 0)
	var walk func(*xmlNode)
	walk = func(n *xmlNode) {
		if n.isText() {
			return
		}
		if strings.EqualFold(n.name.Local, "p") {
			if line, ok := parseLine(n, keyed); ok {
				lines = append(lines, line)
			}
			return
		}
		for _, child := range n.children {
			walk(child)
		}
	}
	walk(root)
	sort.SliceStable(lines, func(i, j int) bool {
		return lines[i].Start < lines[j].Start
	})
	result.Lines = lines
	return result, nil
}
