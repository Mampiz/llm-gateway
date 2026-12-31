package azure

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Identity gets tokens from Microsoft Entra ID with the identity of the pod, so
// that there is no key to keep or to lose. AKS Workload Identity gives the pod a
// token of Kubernetes, and Entra ID changes it for one of its own.
// https://learn.microsoft.com/en-us/entra/identity-platform/v2-oauth2-client-creds-grant-flow
type Identity struct {
	Authority string // https://login.microsoftonline.com/
	Tenant    string
	ClientID  string
	TokenFile string
	Scope     string // https://ai.azure.com/.default

	HTTP *http.Client

	mu      sync.Mutex
	token   string
	renewAt time.Time
}

// Authorize is a Credential.
func (i *Identity) Authorize(r *http.Request) error {
	token, err := i.get(r.Context())
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", "Bearer "+token)
	return nil
}

// get returns a token, a new one if the last is about to expire. The requests that
// come meanwhile wait for it instead of asking for their own.
func (i *Identity) get(ctx context.Context) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if time.Now().Before(i.renewAt) {
		return i.token, nil
	}

	// Not the context of the request alone: whoever waits behind it needs the
	// token too, and one that hangs must not hold them all.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	// Read every time, because Kubernetes renews it.
	assertion, err := os.ReadFile(i.TokenFile)
	if err != nil {
		return "", fmt.Errorf("reading the token of the pod: %w", err)
	}
	form := url.Values{
		"grant_type":            {"client_credentials"},
		"client_id":             {i.ClientID},
		"scope":                 {i.Scope},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion":      {strings.TrimSpace(string(assertion))},
	}
	endpoint := strings.TrimRight(i.Authority, "/") + "/" + url.PathEscape(i.Tenant) + "/oauth2/v2.0/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("asking Entra ID for a token: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := i.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("asking Entra ID for a token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer)
	if answer.Error != "" {
		// The description says what is wrong with the federation, and it has
		// identifiers but no secret.
		return "", fmt.Errorf("Entra ID refused the identity of the pod: %s: %s", answer.Error, answer.Description) //nolint:staticcheck // a name
	}
	if err != nil || resp.StatusCode != http.StatusOK || answer.AccessToken == "" {
		return "", fmt.Errorf("Entra ID gave no token, with status %d", resp.StatusCode) //nolint:staticcheck // a name
	}

	// Renewed at four fifths of its life, so that no request leaves with a token
	// that expires on the way.
	i.token = answer.AccessToken
	i.renewAt = time.Now().Add(time.Duration(answer.ExpiresIn) * time.Second * 4 / 5)
	return i.token, nil
}
