package mask

import (
	"strings"
	"testing"
)

func TestHide(t *testing.T) {
	for text, want := range map[string]string{
		"write to ana.lopez+x@example.com, please": "write to [EMAIL_1], please",
		"josé@exämple.es.":                         "[EMAIL_1].",
		"a@b.co and c@d.co and a@b.co":             "[EMAIL_1] and [EMAIL_2] and [EMAIL_1]",
		"“a@b.co”, ¿c@d.co?":                       "“[EMAIL_1]”, ¿[EMAIL_2]?",
		"a@b.co2":                                  "[EMAIL_1]2",
		"€4111111111111111€":                       "€[CARD_1]€",
		"mailto:<a@b.co>":                          "mailto:<[EMAIL_1]>",

		// Published examples, not real accounts.
		"to ES91 2100 0418 4502 0005 1332 GRACIAS":  "to [IBAN_1] GRACIAS",
		"es9121000418450200051332":                  "[IBAN_1]",
		"DE89370400440532013000, 2 payments":        "[IBAN_1], 2 payments",
		"GB29 NWBK 6016 1331 9268 19 before 12 May": "[IBAN_1] before 12 May",
		"ES91 2100 0418 4502 0005 1333":             "ES91 2100 0418 4502 0005 1333", // wrong digit

		"card 4111 1111 1111 1111 12/28":  "card [CARD_1] 12/28",
		"2 x 5555-5555-5555-4444":         "2 x [CARD_1]",
		"amex 378282246310005!":           "amex [CARD_1]!",
		"3 4111111111111111":              "3 [CARD_1]",
		"4111 1111 1111 1112":             "4111 1111 1111 1112",             // wrong digit
		"order 41111111111111110000":      "order 41111111111111110000",      // longer than a card
		"since 1767139200000 and 1.5e300": "since 1767139200000 and 1.5e300", // a date in milliseconds

		"DNI 12345678Z":          "DNI [DNI_1]",
		"12.345.678-z":           "[DNI_1]",
		"NIE X1234567L and more": "NIE [DNI_1] and more",
		"12345678A":              "12345678A", // wrong letter
		"commit 912345678Z":      "commit 912345678Z",

		"":                             "",
		"nothing here [EMAIL_9] @ all": "nothing here [EMAIL_9] @ all",
	} {
		if got := New(Kinds()).Hide(text); got != want {
			t.Errorf("Hide(%q)\n got %q\nwant %q", text, got, want)
		}
	}
}

func TestHide_OnlyTheKindsAsked(t *testing.T) {
	m := New([]Kind{Card})
	if got, want := m.Hide("a@b.co 4111111111111111"), "a@b.co [CARD_1]"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if m.Counts()[Card] != 1 || m.Counts()[Email] != 0 {
		t.Errorf("counts = %v", m.Counts())
	}
}

func TestHideJSON(t *testing.T) {
	for text, want := range map[string]string{
		`{"b":1.50, "a":"x"}`:                     `{"b":1.50, "a":"x"}`, // untouched, spaces included
		`{"card": 4111111111111111}`:              `{"card":"[CARD_1]"}`,
		`{"to":["a@b.co"],"cc":{"x":"<a@b.co>"}}`: `{"cc":{"x":"<[EMAIL_1]>"},"to":["[EMAIL_1]"]}`,
		`{"to":"a@b.co"`:                          `{"to":"[EMAIL_1]"`, // not JSON
		`{"to":"a@b.co"} {"to":"a@b.co"}`:         `{"to":"[EMAIL_1]"} {"to":"[EMAIL_1]"}`,
	} {
		if got := New(Kinds()).HideJSON(text); got != want {
			t.Errorf("HideJSON(%s)\n got %s\nwant %s", text, got, want)
		}
	}
}

func TestRestore(t *testing.T) {
	m := New(Kinds())
	text := "a@b.co pays with 4111 1111 1111 1111"
	hidden := m.Hide(text)
	if strings.Contains(hidden, "a@b.co") || strings.Contains(hidden, "4111") {
		t.Fatalf("hidden = %q", hidden)
	}
	if got := m.Restore(hidden); got != text {
		t.Errorf("got %q, want %q", got, text)
	}
	if got := m.Restore("[EMAIL_7] [EMAIL_1"); got != "[EMAIL_7] [EMAIL_1" {
		t.Errorf("a placeholder that never was = %q", got)
	}
}

// Wherever the vendor cuts the text, the client reads the same.
func TestStream_AnyCut(t *testing.T) {
	m := New(Kinds())
	want := "Dear a@b.co [sic], [ [EMAIL_9] and a@b.co, a[0] = 4111111111111111 [EMA"
	hidden := m.Hide(want)
	for size := 1; size <= len(hidden); size++ {
		s := m.Stream()
		var got strings.Builder
		for rest := hidden; rest != ""; {
			n := min(size, len(rest))
			got.WriteString(s.Next(rest[:n]))
			rest = rest[n:]
		}
		got.WriteString(s.Rest())
		if got.String() != want {
			t.Fatalf("in pieces of %d:\n got %q\nwant %q", size, got.String(), want)
		}
	}
}

func TestStream_HoldsNothingElseBack(t *testing.T) {
	m := New(Kinds())
	m.Hide("a@b.co")
	s := m.Stream()
	for _, piece := range []string{"plain", "a[0]", "[link](x)", "[E"} {
		want := piece
		if piece == "[E" {
			want = ""
		}
		if got := s.Next(piece); got != want {
			t.Errorf("Next(%q) = %q, want %q", piece, got, want)
		}
	}
}

func FuzzRoundTrip(f *testing.F) {
	f.Add("a@b.co ES91 2100 0418 4502 0005 1332 4111111111111111 12345678Z")
	f.Add("[EMAIL_1 a@b.co")
	f.Fuzz(func(t *testing.T, text string) {
		if placeholder.MatchString(text) {
			t.Skip("a text that already has placeholders is ambiguous")
		}
		m := New(Kinds())
		if got := m.Restore(m.Hide(text)); got != text {
			t.Errorf("got %q, want %q", got, text)
		}
	})
}
