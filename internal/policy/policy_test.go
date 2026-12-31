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
    budget: {usd: 50, per: month}
prices:
  "claude-*": {input: 4, output: 20}
  claude-haiku-5-5: {input: 0.1, output: 0.5}
  local: {input: 0, output: 0}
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

func TestPriceOf(t *testing.T) {
	p, err := parse([]byte(valid), []string{"alice", "bob", "ci"})
	if err != nil {
		t.Fatal(err)
	}
	for model, want := range map[string]float64{
		"claude-opus-5-6":  24,
		"claude-haiku-5-5": 0.6,
		"local":            0,
	} {
		price, ok := p.PriceOf(model)
		if !ok {
			t.Errorf("%s has no price", model)
			continue
		}
		if got := price.Cost(1_000_000, 1_000_000).Dollars(); got != want {
			t.Errorf("a million tokens each way of %s = %v USD, want %v", model, got, want)
		}
	}
	if _, ok := p.PriceOf("gpt-4o"); ok {
		t.Error("a model that is not in the file has a price")
	}
}

func TestMatches(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"*", "azure/gpt-4o", true},
		{"*", "", true},
		{"azure/*", "azure/gpt-4o", true},
		{"azure/*", "gpt-4o", false},
		{"gpt-4o", "gpt-4o-mini", false},
		{"*-mini", "gpt-4o-mini", true},
		{"*-mini", "gpt-4o-mini-2", false},
		{"gpt-*-mini", "gpt-mini", false},
		{"a*b*c", "a-b-b-c", true},
		{"a*b*c", "a-c-b", false},
		{"a*a", "a", false},
	} {
		if got := matches(tc.pattern, tc.name); got != tc.want {
			t.Errorf("matches(%q, %q) = %v", tc.pattern, tc.name, got)
		}
	}
}

func TestParse_Refuses(t *testing.T) {
	keys := []string{"alice"}
	for name, tc := range map[string]struct{ file, want string }{
		"an empty file":              {"", "no teams"},
		"a misspelled field":         {"teams: {a: {keys: [alice], model: [x]}}", "field model not found"},
		"a team without models":      {"teams: {a: {keys: [alice]}}", `team "a" has no models`},
		"an empty team":              {"teams: {a: }", `team "a" is empty`},
		"a model without a name":     {"teams: {a: {keys: [alice], models: ['']}}", "a model without a name"},
		"a key without a team":       {"teams: {a: {models: [x]}}", "key number 1 has no team"},
		"a key that is not there":    {"teams: {a: {keys: [alice, eve], models: [x]}}", `the key "eve", which does not exist`},
		"a mask that does not exist": {"teams: {a: {keys: [alice], models: [x], mask: [emial]}}", `nobody knows how to mask "emial"`},
		"a budget of nothing":        {"teams: {a: {keys: [alice], models: [x], budget: {per: day}}}\nprices: {x: {input: 1, output: 1}}", "more than 0 usd"},
		"a budget per week":          {"teams: {a: {keys: [alice], models: [x], budget: {usd: 1, per: week}}}\nprices: {x: {input: 1, output: 1}}", "per day or per month"},
		"a budget and no prices":     {"teams: {a: {keys: [alice], models: [x], budget: {usd: 1, per: day}}}", "no prices to count it with"},
		"half a price":               {"teams: {a: {keys: [alice], models: [x]}}\nprices: {x: {input: 1}}", "needs an input and an output price"},
		"a negative price":           {"teams: {a: {keys: [alice], models: [x]}}\nprices: {x: {input: 1, output: -1}}", "needs an input and an output price"},
		"a key in two teams":         {"teams: {a: {keys: [alice], models: [x]}, b: {keys: [alice], models: [x]}}", `key "alice" is in the teams`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parse([]byte(tc.file), keys)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}
