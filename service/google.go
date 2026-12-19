package main

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
)

const scope = "https://www.googleapis.com/auth/firebase.messaging"

const refreshTimeout = 10 * time.Second

func googleClient() (*http.Client, error) {
	creds, err := credentials.DetectDefault(&credentials.DetectOptions{
		Scopes:              []string{scope},
		DisableAsyncRefresh: true,
		Client:              &http.Client{Timeout: refreshTimeout},
		// SDK debug logging includes metadata token responses.
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: &googleTransport{creds: creds, refresh: make(chan struct{}, 1)}}, nil
}

type googleTransport struct {
	creds   *auth.Credentials
	refresh chan struct{}
}

func (g *googleTransport) token(parent context.Context) (*auth.Token, error) {
	ctx, cancel := context.WithTimeout(parent, refreshTimeout)
	defer cancel()
	// ADC serializes cache misses. Bound waiting for another refresh too.
	select {
	case g.refresh <- struct{}{}:
		defer func() { <-g.refresh }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return g.creds.Token(ctx)
}

func (g *googleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := g.token(req.Context())
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	signed := req.Clone(req.Context())
	signed.Header.Set("Authorization", "Bearer "+token.Value)
	return http.DefaultTransport.RoundTrip(signed)
}
