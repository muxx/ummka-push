package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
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
	for _, l := range []net.Listener{api, health} {
		_ = l.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
		conn, err := l.Accept()
		if err == nil {
			_ = conn.Close()
			t.Fatal("unexpected connection")
		}
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("listener still open: %v", err)
		}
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

func TestMetadataRefreshDeadline(t *testing.T) {
	started := make(chan struct{})
	first := sync.OnceFunc(func() { close(started) })
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/computeMetadata/v1/instance/service-accounts/default/token" {
			t.Error("unexpected metadata path")
		}
		first()
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer metadata.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(metadata.URL, "http://"))
	client, err := googleClient()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	result := fcm(client, "ummka-app")(ctx, delivery{Token: "device", EventID: "abcdefghijklmnop"})
	if result.status != 503 || time.Since(start) > 2*time.Second || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("metadata fetch outlived the delivery deadline or returned early")
	}
	select {
	case <-started:
	default:
		t.Fatal("metadata service never called")
	}
}

func TestMetadataAuthorizationWithoutLogging(t *testing.T) {
	log, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stderr
	os.Stderr = log
	defer func() { os.Stderr = original; _ = log.Close() }()
	t.Setenv("GOOGLE_SDK_GO_LOGGING_LEVEL", "debug")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"synthetic-metadata-token","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer metadata.Close()
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(metadata.URL, "http://"))
	client, err := googleClient()
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-metadata-token" {
			t.Error("wrong bearer header")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 204 || req.Header.Get("Authorization") != "" {
		t.Fatal("unexpected response or mutated caller headers")
	}
	data, err := os.ReadFile(log.Name())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "synthetic-metadata-token") {
		t.Fatal("ADC token appeared in the debug log")
	}
}
