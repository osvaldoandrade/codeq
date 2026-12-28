package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type client struct {
	baseURL       string
	producerToken string
	workerToken   string
	admin         bool
	httpClient    *http.Client
}

func (c *client) request(method, path string, token string, body any) (int, []byte, error) {
	var buf *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		buf = bytes.NewReader(b)
	} else {
		buf = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, c.baseURL+path, buf)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if c.admin {
		req.Header.Set("X-Role", "ADMIN")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out, nil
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
		httpClient:    &http.Client{Timeout: 30 * time.Second, Transport: transport},
	}, nil
}

func isLocalURL(u string) bool {
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "localhost" || host == "127.0.0.1"
}

func producerAuthToken(producer, worker string) string {
	if strings.TrimSpace(producer) != "" {
		return producer
	}
	if strings.TrimSpace(worker) != "" {
		return worker
	}
	return ""
}
