// Package policy says what each team may do with the gateway.
//
// The rules are a file, so a change to them is a pull request with a review
// and a history, and not a click that nobody remembers. Every API key belongs
// to one team, and what the file does not allow is refused.
package policy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/Mampiz/llm-gateway/internal/budget"
	"github.com/Mampiz/llm-gateway/internal/mask"
)

// Team is a group of API keys with the same rights.
type Team struct {
	Name string `yaml:"-"`

	// Keys are the names of its API keys, as in GATEWAY_API_KEYS. The file
	// never holds a secret.
	Keys []string `yaml:"keys"`

	// Models are the models it may use, where * stands for
	// any text: claude-*.
	Models []string `yaml:"models"`

	// Tools are the tools of MCP servers that it may use, as server/tool, with
	// the same *: github/get_*. None means none.
	Tools []string `yaml:"tools"`

	// Budget is what it may spend. Nil means that nobody set a limit.
	Budget *Budget `yaml:"budget"`

	// Mask is the personal data that the vendors must not see.
	Mask []mask.Kind `yaml:"mask"`
}

// Budget is a limit on what a team spends in each period.
type Budget struct {
	USD float64       `yaml:"usd"`
	Per budget.Period `yaml:"per"`
}

// Limit returns the budget as an amount.
func (b *Budget) Limit() budget.Amount { return budget.Dollars(b.USD) }

// Price is what a model costs, in dollars per million tokens. They are pointers
// to tell a model that is free from a price that somebody forgot.
type Price struct {
	Input  *float64 `yaml:"input"`
	Output *float64 `yaml:"output"`
}

// Cost returns the cost of a request.
func (p Price) Cost(prompt, completion int) budget.Amount {
	return budget.Dollars((float64(prompt)**p.Input + float64(completion)**p.Output) / 1e6)
}

// Allows reports whether the team may use a model.
func (t *Team) Allows(model string) bool {
	return slices.ContainsFunc(t.Models, func(pattern string) bool {
		return matches(pattern, model)
	})
}

// matches reports whether a name fits a pattern, where * stands for any text. It
// is not path.Match, whose * stops at a slash: here "*" means every model, and
// some have one in the name.
func matches(pattern, name string) bool {
	first, rest, wild := strings.Cut(pattern, "*")
	if !wild {
		return pattern == name
	}
	name, ok := strings.CutPrefix(name, first)
	if !ok {
		return false
	}
	parts := strings.Split(rest, "*")
	last := parts[len(parts)-1]
	for _, part := range parts[:len(parts)-1] {
		// The first place is enough: it leaves the most for the others.
		_, after, found := strings.Cut(name, part)
		if !found {
			return false
		}
		name = after
	}
	return strings.HasSuffix(name, last)
}

// Policy is a policy file, ready to be asked.
type Policy struct {
	Teams map[string]*Team `yaml:"teams"`

	// Prices are by model, with the same patterns.
	Prices map[string]Price `yaml:"prices"`

	// MCP are the servers that have the tools, by the name that the clients use.
	MCP map[string]*MCPServer `yaml:"mcp"`

	byKey map[string]*Team
}

// MCPServer is a server of the Model Context Protocol.
type MCPServer struct {
	URL string `yaml:"url"`

	// TokenEnv is the environment variable with the token of the gateway for
	// this server. The file never holds a secret.
	TokenEnv string `yaml:"token_env"`

	// Token is what the variable has. Load reads it.
	Token string `yaml:"-"`
}

// AllowsTool reports whether the team may use a tool of a server.
func (t *Team) AllowsTool(server, tool string) bool {
	return slices.ContainsFunc(t.Tools, func(pattern string) bool {
		s, name, _ := strings.Cut(pattern, "/")
		return matches(s, server) && matches(name, tool)
	})
}

// AllowsServer reports whether the team may use any tool of a server.
func (t *Team) AllowsServer(server string) bool {
	return slices.ContainsFunc(t.Tools, func(pattern string) bool {
		s, _, _ := strings.Cut(pattern, "/")
		return matches(s, server)
	})
}

// TeamOf returns the team of an API key.
func (p *Policy) TeamOf(key string) (*Team, bool) {
	t, ok := p.byKey[key]
	return t, ok
}

// HasBudgets reports whether any team has one.
func (p *Policy) HasBudgets() bool {
	for _, team := range p.Teams {
		if team.Budget != nil {
			return true
		}
	}
	return false
}

// checkTool finds what is wrong in a rule about tools. One for a server that does
// not exist would look like a permission and never be one.
func (p *Policy) checkTool(team, pattern string) []error {
	server, tool, ok := strings.Cut(pattern, "/")
	if !ok || server == "" || tool == "" {
		return []error{fmt.Errorf("team %q: a tool is server/tool, not %q", team, pattern)}
	}
	for name := range p.MCP {
		if matches(server, name) {
			return nil
		}
	}
	return []error{fmt.Errorf("team %q has the tool %q, and there is no server with that name in mcp", team, pattern)}
}

// serverName is what fits in a path without an escape, and in a pattern without
// a doubt.
var serverName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func (s *MCPServer) load(name string) error {
	if !serverName.MatchString(name) {
		return errors.New("the name can only have letters, digits, - and _")
	}
	if s == nil {
		return errors.New("it has no url")
	}
	u, err := url.Parse(s.URL)
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("it needs an url that starts with http:// or https://")
	}
	if u.User != nil {
		// Without quoting it: errors go to the log.
		return errors.New("the url has a password, use token_env")
	}
	if s.TokenEnv != "" {
		if s.Token = os.Getenv(s.TokenEnv); s.Token == "" {
			return fmt.Errorf("the variable %s is empty", s.TokenEnv)
		}
	}
	return nil
}

// PriceOf returns the price of a model. The longest pattern wins, so that an
// exact name goes before a family of models.
func (p *Policy) PriceOf(model string) (Price, bool) {
	best, found := "", false
	for pattern := range p.Prices {
		if !matches(pattern, model) {
			continue
		}
		if !found || len(pattern) > len(best) || len(pattern) == len(best) && pattern < best {
			best, found = pattern, true
		}
	}
	return p.Prices[best], found
}

// Load reads a policy file. keys are the names of the API keys that the
// gateway accepts, and each one must have a team: a key that was forgotten
// would otherwise be found out by its owner, in production.
func Load(file string, keys []string) (*Policy, error) {
	raw, err := os.ReadFile(file) //nolint:gosec // the operator chooses the path
	if err != nil {
		return nil, err
	}
	p, err := parse(raw, keys)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return p, nil
}

func parse(raw []byte, keys []string) (*Policy, error) {
	p := &Policy{byKey: make(map[string]*Team)}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	// A misspelled field must not become a rule that is silently missing.
	dec.KnownFields(true)
	if err := dec.Decode(p); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(p.Teams) == 0 {
		return nil, errors.New("no teams")
	}

	var problems []error
	for name, team := range p.Teams {
		if team == nil {
			problems = append(problems, fmt.Errorf("team %q is empty", name))
			continue
		}
		team.Name = name
		if len(team.Models) == 0 && len(team.Tools) == 0 {
			problems = append(problems, fmt.Errorf("team %q has no models and no tools", name))
		}
		for _, pattern := range team.Tools {
			problems = append(problems, p.checkTool(name, pattern)...)
		}
		for _, pattern := range team.Models {
			if pattern == "" {
				problems = append(problems, fmt.Errorf("team %q has a model without a name", name))
			}
		}
		for _, kind := range team.Mask {
			if !kind.Valid() {
				problems = append(problems, fmt.Errorf("team %q: nobody knows how to mask %q, only %v", name, kind, mask.Kinds()))
			}
		}
		if b := team.Budget; b != nil {
			if !(b.USD > 0) || math.IsInf(b.USD, 1) {
				problems = append(problems, fmt.Errorf("team %q: a budget needs more than 0 usd", name))
			}
			if !b.Per.Valid() {
				problems = append(problems, fmt.Errorf("team %q: a budget is per day or per month, not %q", name, b.Per))
			}
			if len(p.Prices) == 0 {
				problems = append(problems, fmt.Errorf("team %q has a budget, and there are no prices to count it with", name))
			}
		}
		for _, key := range team.Keys {
			if other, taken := p.byKey[key]; taken {
				problems = append(problems, fmt.Errorf("key %q is in the teams %q and %q", key, other.Name, name))
			}
			if !slices.Contains(keys, key) {
				problems = append(problems, fmt.Errorf("team %q has the key %q, which does not exist", name, key))
			}
			p.byKey[key] = team
		}
	}
	for name, server := range p.MCP {
		if err := server.load(name); err != nil {
			problems = append(problems, fmt.Errorf("mcp: %q: %w", name, err))
		}
	}
	for pattern, price := range p.Prices {
		for _, usd := range []*float64{price.Input, price.Output} {
			if usd == nil || !(*usd >= 0) || math.IsInf(*usd, 1) {
				problems = append(problems, fmt.Errorf("prices: %q needs an input and an output price", pattern))
				break
			}
		}
	}
	for i, key := range keys {
		if _, ok := p.byKey[key]; !ok {
			// By its position: a name swapped with its secret ends up here,
			// and errors go to the log.
			problems = append(problems, fmt.Errorf("key number %d has no team", i+1))
		}
	}

	// Maps have no order, and an error that changes on every start is hard to
	// search for.
	slices.SortFunc(problems, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	if err := errors.Join(problems...); err != nil {
		return nil, err
	}
	return p, nil
}
