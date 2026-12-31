// Package azure serves the models of an Azure OpenAI resource.
//
// Its v1 API is the one of OpenAI, with two differences: the credentials, and that
// a model goes by the name of its deployment.
// https://learn.microsoft.com/en-us/azure/foundry/openai/api-version-lifecycle
package azure

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/Mampiz/llm-gateway/internal/provider"
	"github.com/Mampiz/llm-gateway/internal/provider/openai"
)

// Prefix routes a model here: azure/gpt-4o is the deployment gpt-4o. It has to be
// explicit, because a deployment can have the name of a model that OpenAI serves
// too, and falling back from one to the other is a good use of a gateway.
const Prefix = "azure/"

// Client is an Azure OpenAI resource.
type Client struct{ api *openai.Client }

var _ provider.Provider = (*Client)(nil)

// Credential adds what proves who is asking to a request.
type Credential func(*http.Request) error

// Key returns the credential of a resource with keys.
func Key(key string) Credential {
	return func(r *http.Request) error {
		r.Header.Set("api-key", key)
		return nil
	}
}

// New builds a Client for the endpoint of a resource, such as
// https://my-resource.openai.azure.com.
func New(endpoint string, credential Credential, httpClient *http.Client) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("azure: %q is not the endpoint of a resource, want https://NAME.openai.azure.com", endpoint)
	}
	// The portal shows the endpoint with and without the path of the API.
	base := strings.TrimSuffix(strings.TrimRight(endpoint, "/"), "/openai/v1") + "/openai/v1"
	return &Client{api: openai.NewCompatible("azure", base, credential, httpClient)}, nil
}

// Name implements provider.Provider.
func (c *Client) Name() string { return c.api.Name() }

// Chat implements provider.Provider.
func (c *Client) Chat(ctx context.Context, req provider.ChatRequest) (*provider.ChatResponse, error) {
	req.Model = strings.TrimPrefix(req.Model, Prefix)
	return c.api.Chat(ctx, req)
}

// ChatStream implements provider.Provider.
func (c *Client) ChatStream(ctx context.Context, req provider.ChatRequest) (provider.Stream, error) {
	req.Model = strings.TrimPrefix(req.Model, Prefix)
	return c.api.ChatStream(ctx, req)
}
