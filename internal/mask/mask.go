// Package mask hides personal data from the vendors that answer.
//
// Each value becomes a placeholder such as [EMAIL_1] on its way out, and the
// placeholder becomes the value again in the answer. The model can still talk
// about "the address of the customer" and the vendor never sees it.
//
// It only looks for data with a shape that can be checked. Names and postal
// addresses have none, and this package does not find them.
package mask

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Kind is a kind of personal data.
type Kind string

// The kinds that the package can find.
const (
	Email Kind = "email"
	IBAN  Kind = "iban"
	Card  Kind = "card"
	DNI   Kind = "dni" // the Spanish identity number, and the one for foreigners
)

// finder finds the values of one kind. The expression says where a value may
// start and how far it may go, and size says how much of that really is one, or
// zero. Numbers are written with spaces in the middle and followed by more
// numbers, so the expression alone takes too much.
type finder struct {
	kind Kind
	may  *regexp.Regexp
	size func(s string) int
}

// The order matters: the longest numbers go first, so that nothing takes a piece
// of them.
var finders = []finder{
	{Email, regexp.MustCompile(`[\p{L}\p{N}._%+'-]+@[\p{L}\p{N}-]+(?:\.[\p{L}\p{N}-]+)*\.\p{L}{2,}`), func(s string) int { return len(s) }},
	{IBAN, regexp.MustCompile(`[A-Za-z]{2}[0-9]{2}(?:[ -]?[A-Za-z0-9]){11,30}`), ibanSize},
	{Card, regexp.MustCompile(`[2-6](?:[ -]?[0-9]){14,15}`), cardSize},
	{DNI, regexp.MustCompile(`(?:[XYZxyz][ -]?[0-9]|[0-9]{2})[.]?[0-9]{3}[.]?[0-9]{3}[ -]?[A-Za-z]`), dniSize},
}

// Kinds returns every kind there is.
func Kinds() []Kind {
	kinds := make([]Kind, len(finders))
	for i, f := range finders {
		kinds[i] = f.kind
	}
	return kinds
}

// Valid reports whether the package knows a kind.
func (k Kind) Valid() bool { return slices.Contains(Kinds(), k) }

// Mask remembers what it has hidden during one request.
type Mask struct {
	kinds  []Kind
	names  map[string]string // by value
	values map[string]string // by placeholder
	counts map[Kind]int
}

// New returns a mask for the given kinds.
func New(kinds []Kind) *Mask {
	return &Mask{
		kinds:  kinds,
		names:  make(map[string]string),
		values: make(map[string]string),
		counts: make(map[Kind]int),
	}
}

// Active reports whether there is anything to look for.
func (m *Mask) Active() bool { return len(m.kinds) > 0 }

// Counts returns how many different values were hidden, by kind.
func (m *Mask) Counts() map[Kind]int { return m.counts }

// Hide replaces the personal data of a text. The same value always gets the same
// placeholder, and the numbers follow the order of appearance. So a conversation
// that grows keeps the ones it had, which is what lets a vendor reuse its cache.
func (m *Mask) Hide(text string) string {
	for _, f := range finders {
		if slices.Contains(m.kinds, f.kind) {
			text = m.hide(f, text)
		}
	}
	return text
}

func (m *Mask) hide(f finder, text string) string {
	var out strings.Builder
	done, from := 0, 0
	for from < len(text) {
		loc := f.may.FindStringIndex(text[from:])
		if loc == nil {
			break
		}
		start, end := from+loc[0], from+loc[1]
		size := 0
		if before, _ := utf8.DecodeLastRuneInString(text[:start]); !isWord(before) {
			size = f.size(text[start:end])
			// What follows may be the rest of a longer number.
			if after, _ := utf8.DecodeRuneInString(text[start+size:]); isWord(after) && f.kind != Email {
				size = 0
			}
		}
		if size == 0 {
			from = start + 1
			continue
		}
		out.WriteString(text[done:start])
		out.WriteString(m.name(f.kind, text[start:start+size]))
		done, from = start+size, start+size
	}
	if done == 0 {
		return text
	}
	out.WriteString(text[done:])
	return out.String()
}

func (m *Mask) name(kind Kind, value string) string {
	if name, ok := m.names[value]; ok {
		return name
	}
	m.counts[kind]++
	name := fmt.Sprintf("[%s_%d]", strings.ToUpper(string(kind)), m.counts[kind])
	m.names[value] = name
	m.values[name] = value
	return name
}

// HideAll replaces the personal data in every text of a decoded JSON value. It
// returns a copy.
func (m *Mask) HideAll(v any) any {
	switch v := v.(type) {
	case string:
		return m.Hide(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = m.HideAll(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = m.HideAll(item)
		}
		return out
	case json.Number:
		if hidden := m.Hide(v.String()); hidden != v.String() {
			return hidden
		}
		return v
	default:
		return v
	}
}

// HideJSON replaces the personal data in a JSON text and leaves it valid: a
// number, such as a card without quotes, becomes a string. A text that is not
// JSON gets the same treatment as any other.
func (m *Mask) HideJSON(text string) string {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || dec.More() {
		return m.Hide(text)
	}
	before := len(m.names)
	hidden := m.HideAll(v)
	if len(m.names) == before && m.Hide(text) == text {
		return text
	}
	var out strings.Builder
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if enc.Encode(hidden) != nil {
		return m.Hide(text)
	}
	return strings.TrimSpace(out.String())
}

var placeholder = regexp.MustCompile(`\[[A-Z]+_[0-9]+\]`)

// Restore puts the values back in a text.
func (m *Mask) Restore(text string) string {
	if len(m.values) == 0 {
		return text
	}
	return placeholder.ReplaceAllStringFunc(text, func(name string) string {
		if value, ok := m.values[name]; ok {
			return value
		}
		return name // the model made it up
	})
}

// Stream puts the values back in a text that arrives in pieces, which may cut a
// placeholder anywhere.
type Stream struct {
	mask *Mask
	held string
}

// Stream returns a Stream for one text.
func (m *Mask) Stream() *Stream { return &Stream{mask: m} }

// Next takes a piece and returns what is ready. The start of what may be a
// placeholder stays until the rest of it arrives.
func (s *Stream) Next(piece string) string {
	if len(s.mask.values) == 0 {
		return piece
	}
	text := s.held + piece
	s.held = ""
	if i := strings.LastIndexByte(text, '['); i >= 0 && s.mask.starts(text[i:]) {
		text, s.held = text[:i], text[i:]
	}
	return s.mask.Restore(text)
}

// Rest returns what was still waiting when the text ended.
func (s *Stream) Rest() string {
	rest := s.held
	s.held = ""
	return rest
}

// starts reports whether a text is the start of a placeholder, and not all of it.
func (m *Mask) starts(text string) bool {
	for name := range m.values {
		if len(text) < len(name) && strings.HasPrefix(name, text) {
			return true
		}
	}
	return false
}

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
