package cli

import (
	"context"
	"net/http"
	"strings"
)

// client is what codeq admin backup sends its request with.
type client struct {
	baseURL       string
	producerToken string
	workerToken   string
	admin         bool
	httpClient    *http.Client
}

// stream sends a request whose answer takes as long as it takes. ctx ends it.
func (c *client) stream(ctx context.Context, method, path, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if c.admin {
		req.Header.Set("X-Role", "ADMIN")
	}
	return c.httpClient.Do(req)
}

func newClient(baseURL, producerToken, workerToken string, admin bool, security *tlsSettings) (*client, error) {
	transport, err := security.transport()
	if err != nil {
		return nil, err
	}
	return &client{
		baseURL:       strings.TrimRight(baseURL, "/"),
		producerToken: producerToken,
		workerToken:   workerToken,
		admin:         admin,
		httpClient:    &http.Client{Transport: transport},
	}, nil
}
