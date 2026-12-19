package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"
)

func TestObserve(t *testing.T) {
	p := &probe{}
	msg := model.PushNotification{PostId: "post", Type: model.PushTypeMessage, Message: "original"}
	original := msg
	for _, m := range []*model.PushNotification{nil, {}, {Type: model.PushTypeClear, PostId: "post"}, &msg} {
		replacement, reason := p.NotificationWillBePushed(m, "user")
		if replacement != nil || reason != "" {
			t.Fatal("interfered with official delivery")
		}
	}
	if msg.Message != original.Message || msg.PostId != original.PostId {
		t.Fatal("changed the original")
	}
	for _, tc := range []struct {
		user   string
		status int
		body   string
	}{
		{"", http.StatusUnauthorized, ""}, {"other", http.StatusOK, "0"}, {"user", http.StatusOK, "1"},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?post=post", nil)
		r.Header.Set("Mattermost-User-Id", tc.user)
		w := httptest.NewRecorder()
		p.ServeHTTP(nil, w, r)
		if w.Code != tc.status || w.Body.String() != tc.body {
			t.Errorf("caller %q: %d %q", tc.user, w.Code, w.Body.String())
		}
	}
}
