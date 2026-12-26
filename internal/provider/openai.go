package provider

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"time"
)

// GeminiURL is Google's address for requests in the OpenAI format.
const GeminiURL = "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions"

const (
	connectTimeout = 5 * time.Second
	idleConns      = 200 // connections we keep open for the next requests
)

// OpenAI is any provider that accepts the OpenAI format, so it does not
// translate anything.
type OpenAI struct {
	url    string
	apiKey string
	client *http.Client
}

// NewOpenAI returns a provider. An empty apiKey means that it needs none.
func NewOpenAI(url, apiKey string) *OpenAI {
	// This limits only the connection. The caller limits the answer with ctx. We do
	// not set http.Client.Timeout, because it would also cut long answers.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
	// Go keeps only 2 idle connections per server by default. With many clients,
	// many requests would then open a new one, which is slow.
	transport.MaxIdleConns, transport.MaxIdleConnsPerHost = idleConns, idleConns

	return &OpenAI{url: url, apiKey: apiKey, client: &http.Client{Transport: transport}}
}

func (p *OpenAI) Chat(ctx context.Context, body []byte) (*Answer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		// This is our key at the provider, never the client's Bawaba key.
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	return &Answer{
		Status:      resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Body:        resp.Body,
	}, nil
}
