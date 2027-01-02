package auth

import (
	"errors"
	"strings"
	"testing"
)

func TestNewStaticStore(t *testing.T) {
	s, err := NewStaticStore("alice:gw_one, ci:gw_two ")
	if err != nil {
		t.Fatalf("NewStaticStore() failed: %v", err)
	}
	if s.Len() != 2 {
		t.Fatalf("Len() = %d, want 2", s.Len())
	}

	key, ok := s.Lookup("gw_one")
	if !ok {
		t.Fatal("a configured secret was not recognised")
	}
	if key.Name != "alice" {
		t.Errorf("Name = %q, want alice", key.Name)
	}
	// Whitespace around an entry must not become part of the secret.
	if _, ok := s.Lookup("gw_two"); !ok {
		t.Error("the trimmed secret was not recognised")
	}
	if _, ok := s.Lookup("gw_nope"); ok {
		t.Error("an unknown secret was accepted")
	}
	if _, ok := s.Lookup(""); ok {
		t.Error("an empty secret was accepted")
	}
}

func TestNewStaticStore_Rejects(t *testing.T) {
	tests := []struct {
		name string
		spec string
		want error
	}{
		{"empty", "", ErrNoKeys},
		{"only separators", " , , ", ErrNoKeys},
		{"no secret", "alice:", nil},
		{"no name", ":gw_one", nil},
		{"no colon", "gw_one", nil},
		// Two callers sharing a credential makes rate limits and audit trails
		// meaningless, so it is a configuration error rather than a quirk.
		{"duplicate secret", "alice:gw_one,bob:gw_one", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := NewStaticStore(tt.spec)
			if err == nil {
				t.Fatalf("NewStaticStore(%q) = %v, nil; want an error", tt.spec, s)
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("error = %v, want %v", err, tt.want)
			}
		})
	}
}

// The store must never be able to hand back a usable credential.
func TestStaticStore_KeepsNoPlaintext(t *testing.T) {
	const secret = "gw_supersecret"

	s, err := NewStaticStore("alice:" + secret)
	if err != nil {
		t.Fatalf("NewStaticStore() failed: %v", err)
	}

	for digest, key := range s.byDigest {
		if strings.Contains(string(digest[:]), secret) {
			t.Error("the secret is recoverable from the store")
		}
		if strings.Contains(key.Name, secret) {
			t.Error("the secret leaked into the key name")
		}
	}
}

func TestGenerate(t *testing.T) {
	first, err := Generate()
	if err != nil {
		t.Fatalf("Generate() failed: %v", err)
	}
	if !strings.HasPrefix(first, KeyPrefix) {
		t.Errorf("key = %q, want the %q prefix", first, KeyPrefix)
	}
	// 24 bytes hex-encoded, plus the prefix.
	if want := len(KeyPrefix) + 48; len(first) != want {
		t.Errorf("length = %d, want %d", len(first), want)
	}

	second, err := Generate()
	if err != nil {
		t.Fatalf("Generate() failed: %v", err)
	}
	if first == second {
		t.Error("two generated keys are identical")
	}
}

// Errors go to the log. Forgetting the name must not put the secret there.
func TestNewStaticStore_NeverQuotesASecret(t *testing.T) {
	for _, spec := range []string{"alice:gw_one,gw_secret", "alice:gw_secret,bob:gw_secret", ":gw_secret"} {
		_, err := NewStaticStore(spec)
		if err == nil {
			t.Fatalf("NewStaticStore(%q) did not fail", spec)
		}
		if strings.Contains(err.Error(), "gw_secret") {
			t.Errorf("the error quotes the secret: %v", err)
		}
	}
}

func TestSeal(t *testing.T) {
	store, err := NewStaticStore("alice:gw_one,bob:gw_two")
	if err != nil {
		t.Fatal(err)
	}
	alice, _ := store.Lookup("gw_one")
	bob, _ := store.Lookup("gw_two")
	sealed := alice.Seal("shop", "a.b")
	if value, ok := alice.Open("shop", sealed); !ok || value != "a.b" {
		t.Errorf("%q %v", value, ok)
	}
	_, other := bob.Open("shop", sealed)
	_, place := alice.Open("bank", sealed)
	_, changed := alice.Open("shop", "x"+sealed)
	_, bare := alice.Open("shop", "a")
	_, empty := alice.Open("shop", "")
	if other || place || changed || bare || empty {
		t.Error("a value opens where it should not", other, place, changed, bare, empty)
	}
}
