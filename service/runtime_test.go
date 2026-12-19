package main

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestSeparatePortsAndDrain(t *testing.T) {
	api, health := listen(t), listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	h := handler("secret", func(ctx context.Context, _ delivery) result {
		close(started)
		select {
		case <-ctx.Done():
			t.Error("active request cancelled")
		case <-release:
		}
		return result{status: http.StatusNoContent}
	})
	done := make(chan error, 1)
	go func() { done <- serveListeners(ctx, api, health, h) }()
	client := &http.Client{Timeout: 5 * time.Second}
	request := func(l net.Listener, method, path string) int {
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+l.Addr().String()+path, strings.NewReader(requestBody))
		if err != nil {
			t.Error(err)
			return 0
		}
		req.Header.Set("Authorization", "Bearer secret")
		resp, err := client.Do(req)
		if err != nil {
			t.Error(err)
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if request(health, "GET", "/healthz") != 204 || request(api, "GET", "/healthz") != 404 || request(health, "POST", "/v1/android") != 404 {
		t.Fatal("management and delivery routes must be isolated")
	}
	resultCode := make(chan int, 1)
	go func() { resultCode <- request(api, "POST", "/v1/android") }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("delivery did not start")
	}
	cancel()
	// Observe listener closure while the in-flight delivery is still blocked.
	conn, err := api.Accept()
	if err == nil {
		_ = conn.Close()
		t.Fatal("unexpected connection")
	}
	select {
	case <-done:
		t.Fatal("shutdown returned before delivery finished")
	default:
	}
	unblock()
	if <-resultCode != 204 {
		t.Fatal("delivery did not finish")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestBusyHealthPortFailsStartup(t *testing.T) {
	occupied := listen(t)
	defer func() { _ = occupied.Close() }()
	if err := serve(t.Context(), "127.0.0.1:0", occupied.Addr().String(), http.NotFoundHandler()); err == nil {
		t.Fatal("started without a health listener")
	}
}
