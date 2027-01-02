// Package auth issues and verifies the gateway's own API keys.
//
// Clients authenticate with keys this gateway hands out, never with a
// provider's credentials. That separation is the point: a leaked client key
// costs one revocation, while a leaked OpenAI key costs a rotation and
// whatever was spent in between.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// KeyPrefix marks a gateway-issued key, so a key found in a log or a git diff
// is recognisable at a glance.
const KeyPrefix = "gw_"

// Key is an authenticated caller.
type Key struct {
	// Name identifies the caller in logs, metrics and rate limit buckets. It
	// is not a secret.
	Name string

	// position is the place of the key in the configuration, from 1.
	position int

	// digest is the one of its secret, and the key that seals with.
	digest [32]byte
}

// Seal marks a value so that only this key can use it. Nothing is stored: the
// mark comes from the secret, so every instance of the gateway knows it, and a
// new secret ends the old values.
func (k Key) Seal(about, value string) string {
	return value + "." + k.mark(about, value)
}

// Open returns a value that this key sealed for the same thing.
func (k Key) Open(about, sealed string) (string, bool) {
	i := strings.LastIndexByte(sealed, '.')
	if i < 0 {
		return "", false
	}
	value := sealed[:i]
	return value, hmac.Equal([]byte(sealed[i+1:]), []byte(k.mark(about, value)))
}

func (k Key) mark(about, value string) string {
	h := hmac.New(sha256.New, k.digest[:])
	_, _ = fmt.Fprintf(h, "%q %q", about, value)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// Store resolves a presented secret to the caller it belongs to.
type Store interface {
	// Lookup reports the key a secret belongs to. The second result is false
	// for any secret that is not recognised.
	Lookup(secret string) (Key, bool)

	// Len reports how many keys are configured, for startup logging.
	Len() int
}

// StaticStore holds a fixed set of keys loaded at startup.
//
// Secrets are kept only as SHA-256 digests: a memory dump or a stray log of
// the process state cannot leak a usable credential.
type StaticStore struct {
	byDigest map[[32]byte]Key
	names    []string
}

var _ Store = (*StaticStore)(nil)

// ErrNoKeys reports an empty configuration, which is almost always a mistake
// rather than an intentional open gateway.
var ErrNoKeys = errors.New("no API keys configured")

// NewStaticStore parses a comma-separated specification of `name:secret`
// pairs, as supplied by GATEWAY_API_KEYS.
//
//	alice:gw_7f3c...,ci:gw_91ab...
//
// Names need not be unique-looking to a human, but duplicated secrets are
// rejected: two callers sharing one credential makes rate limits and audit
// trails meaningless.
//
// The errors say which entry is wrong by its position and never quote it. The
// usual mistake is to forget the name or to swap it with the secret, and then
// what they would quote is the secret, in the log.
func NewStaticStore(spec string) (*StaticStore, error) {
	s := &StaticStore{byDigest: make(map[[32]byte]Key)}

	for i, entry := range strings.Split(spec, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}

		name, secret, ok := strings.Cut(entry, ":")
		name, secret = strings.TrimSpace(name), strings.TrimSpace(secret)
		if !ok || name == "" || secret == "" {
			return nil, fmt.Errorf("key number %d is malformed: want name:secret", i+1)
		}

		digest := sha256.Sum256([]byte(secret))
		if existing, taken := s.byDigest[digest]; taken {
			return nil, fmt.Errorf("keys number %d and %d share the same secret", existing.position, i+1)
		}
		s.byDigest[digest] = Key{Name: name, position: i + 1, digest: digest}
		s.names = append(s.names, name)
	}

	if len(s.byDigest) == 0 {
		return nil, ErrNoKeys
	}
	return s, nil
}

// Lookup implements Store.
func (s *StaticStore) Lookup(secret string) (Key, bool) {
	digest := sha256.Sum256([]byte(secret))

	// The map lookup alone would be constant time enough, but comparing the
	// digests explicitly keeps the intent visible: never compare credentials
	// with ==, whose early exit leaks how much of a guess was right.
	for candidate, key := range s.byDigest {
		if subtle.ConstantTimeCompare(candidate[:], digest[:]) == 1 {
			return key, true
		}
	}
	return Key{}, false
}

// Names returns the name of every key, in the order in which they were given.
func (s *StaticStore) Names() []string { return slices.Clone(s.names) }

// Len implements Store.
func (s *StaticStore) Len() int { return len(s.byDigest) }

// Generate returns a new random key. 24 bytes of entropy is well past the
// point where guessing is the weakest link.
func Generate() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generating key: %w", err)
	}
	return KeyPrefix + hex.EncodeToString(raw[:]), nil
}
