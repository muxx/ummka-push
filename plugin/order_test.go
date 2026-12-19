package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
)

func changeDevice(ctx context.Context, p *pushPlugin, method, tag string) *httptest.ResponseRecorder {
	body := ""
	if method == http.MethodPut {
		body = `{"platform":"android","token":"phone"}`
	}
	r := httptest.NewRequestWithContext(ctx, method, "/v1/device", strings.NewReader(body))
	r.Header.Set("Mattermost-User-Id", "owner")
	if tag != "" {
		r.Header.Set("If-Match", tag)
	}
	w := httptest.NewRecorder()
	p.ServeHTTP(&plugin.Context{SessionId: "login"}, w, r)
	return w
}

func currentTag(t *testing.T, p *pushPlugin) string {
	t.Helper()
	w := changeDevice(t.Context(), p, http.MethodGet, "")
	tag := w.Header().Get("ETag")
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 || len(tag) != 66 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing validator or unexpected registry exposure")
	}
	return tag
}

func TestConditionalRegistration(t *testing.T) {
	p, _ := fixture()
	first := currentTag(t, p)
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		if changeDevice(t.Context(), p, method, "").Code != http.StatusPreconditionRequired {
			t.Fatal("unconditional mutation accepted")
		}
		for _, tag := range []string{"*", "W/" + first, first + ", " + first} {
			if changeDevice(t.Context(), p, method, tag).Code != http.StatusPreconditionFailed {
				t.Fatal("expected an exact registry revision")
			}
		}
	}
	if changeDevice(t.Context(), p, http.MethodDelete, first).Code != http.StatusNoContent ||
		changeDevice(t.Context(), p, http.MethodPut, first).Code != http.StatusPreconditionFailed {
		t.Fatal("no-op deletion allowed a delayed PUT")
	}
	next := currentTag(t, p)
	put := changeDevice(t.Context(), p, http.MethodPut, next)
	if put.Code != http.StatusNoContent || changeDevice(t.Context(), p, http.MethodDelete, next).Code != http.StatusPreconditionFailed {
		t.Fatal("a delayed DELETE superseded the latest PUT")
	}
	repeat := changeDevice(t.Context(), p, http.MethodPut, currentTag(t, p))
	if repeat.Code != http.StatusNoContent || repeat.Header().Get("Ummka-Push-Registration") != put.Header().Get("Ummka-Push-Registration") {
		t.Fatal("a fresh retry must preserve the confirmed binding")
	}
}

type heldWriter struct {
	*fakeAPI
	prefix           string
	reached, release chan struct{}
	once             sync.Once
}

func (a *heldWriter) KVCompareAndSet(key string, old, next []byte) (bool, *model.AppError) {
	if strings.HasPrefix(key, a.prefix) {
		a.once.Do(func() { close(a.reached); <-a.release })
	}
	return a.fakeAPI.KVCompareAndSet(key, old, next)
}

func TestTimedOutPutCannotCommitAfterDelete(t *testing.T) {
	for _, prefix := range []string{"devices:", "binding:"} {
		t.Run(prefix, func(t *testing.T) { checkDelayedPut(t, prefix) })
	}
}
func checkDelayedPut(t *testing.T, prefix string) {
	live, api := fixture()
	peer := &pushPlugin{}
	hold := &heldWriter{fakeAPI: api, prefix: prefix, reached: make(chan struct{}), release: make(chan struct{})}
	peer.SetAPI(hold)
	tag := currentTag(t, live)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- changeDevice(ctx, peer, http.MethodPut, tag).Code }()
	select {
	case <-hold.reached:
	case <-done:
		t.Fatal("PUT did not reach storage")
	}
	// The client has stopped waiting. The storage RPC can still complete on another node.
	cancel()
	deletion := changeDevice(t.Context(), live, http.MethodDelete, currentTag(t, live))
	close(hold.release)
	if <-done != http.StatusPreconditionFailed || deletion.Code != http.StatusNoContent {
		t.Fatal("stale writer rebased an expired request")
	}
	d, _, err := live.load("owner")
	if err != nil || len(d) != 0 || api.records[android("phone").bindingKey()] != nil {
		t.Fatal("stale registration survived deletion")
	}
}
