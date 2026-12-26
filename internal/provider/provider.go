// Package provider talks to the services that run AI models.
package provider

import (
	"context"
	"io"
)

// Provider answers chat requests. The rest of Bawaba only knows the OpenAI
// format, so a provider that uses another one must translate both ways.
type Provider interface {
	// Chat sends a request body in the OpenAI format. It stops if ctx is
	// cancelled. An error means that no answer arrived at all.
	Chat(ctx context.Context, body []byte) (*Answer, error)
}

// Answer is the reply of a provider, in the OpenAI format. The caller must
// close Body.
type Answer struct {
	Status      int
	ContentType string
	Body        io.ReadCloser
}
