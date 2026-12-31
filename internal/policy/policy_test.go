package policy

import (
	"strings"
	"testing"
)

const valid = `
teams:
  payments:
    keys: [alice, ci]
    models: ["claude-*", gpt-4o-mini]
  research:
    keys: [bob]
    models: ["*"]
`

func TestParse(t *testing.T) {
	p, err := parse([]byte(valid), []string{"alice", "bob", "ci"})
	if err != nil {
		t.Fatal(err)
	}
	team, ok := p.TeamOf("ci")
	if !ok || team.Name != "payments" {
		t.Fatalf("team of ci = %+v, %v", team, ok)
	}
	for model, want := range map[string]bool{
		"claude-sonnet-5": true,
		"gpt-4o-mini":     true,
		"gpt-4o":          false,
		"my-claude-1":     false,
		"":                false,
	} {
		if got := team.Allows(model); got != want {
			t.Errorf("Allows(%q) = %v, want %v", model, got, want)
		}
	}
}

func TestParse_Refuses(t *testing.T) {
	keys := []string{"alice"}
	for name, tc := range map[string]struct{ file, want string }{
		"an empty file":           {"", "no teams"},
		"a misspelled field":      {"teams: {a: {keys: [alice], model: [x]}}", "field model not found"},
		"a team without models":   {"teams: {a: {keys: [alice]}}", `team "a" has no models`},
		"an empty team":           {"teams: {a: }", `team "a" is empty`},
		"a broken pattern":        {"teams: {a: {keys: [alice], models: ['[']}}", "not a valid pattern"},
		"a key without a team":    {"teams: {a: {models: [x]}}", "key number 1 has no team"},
		"a key that is not there": {"teams: {a: {keys: [alice, eve], models: [x]}}", `the key "eve", which does not exist`},
		"a key in two teams":      {"teams: {a: {keys: [alice], models: [x]}, b: {keys: [alice], models: [x]}}", `key "alice" is in the teams`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parse([]byte(tc.file), keys)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}
