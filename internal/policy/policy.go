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
	"os"
	"path"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Team is a group of API keys with the same rights.
type Team struct {
	Name string `yaml:"-"`

	// Keys are the names of its API keys, as in GATEWAY_API_KEYS. The file
	// never holds a secret.
	Keys []string `yaml:"keys"`

	// Models are the models it may use, as shell patterns: claude-*.
	Models []string `yaml:"models"`
}

// Allows reports whether the team may use a model.
func (t *Team) Allows(model string) bool {
	return slices.ContainsFunc(t.Models, func(pattern string) bool {
		// The pattern was checked when the file was read.
		ok, _ := path.Match(pattern, model)
		return ok
	})
}

// Policy is a policy file, ready to be asked.
type Policy struct {
	Teams map[string]*Team `yaml:"teams"`

	byKey map[string]*Team
}

// TeamOf returns the team of an API key.
func (p *Policy) TeamOf(key string) (*Team, bool) {
	t, ok := p.byKey[key]
	return t, ok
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
		if len(team.Models) == 0 {
			problems = append(problems, fmt.Errorf("team %q has no models", name))
		}
		for _, pattern := range team.Models {
			if _, err := path.Match(pattern, ""); err != nil {
				problems = append(problems, fmt.Errorf("team %q: %q is not a valid pattern", name, pattern))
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
