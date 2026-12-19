package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

const testPostID = "abcdefghijklmnopqrstuvwxyz"

func testConfig(base string) *configuration {
	return &configuration{ServiceURL: base, Secret: strings.Repeat("x", 32)}
}

func TestDeliveryConfiguration(t *testing.T) {
	for _, url := range []string{"http://example.org", "https://user@example.org", "https://example.org/?private", "https://example.org/#path", "https:///", "file:///tmp", "http://127.0.0.1.example.org"} {
		if testConfig(url).valid() {
			t.Errorf("accepted %q", url)
		}
	}
	if !testConfig("https://example.org/push").valid() || !testConfig("http://127.0.0.1:8080").valid() {
		t.Fatal("valid service address rejected")
	}
	c := testConfig("https://example.org")
	c.Secret = "short"
	if c.valid() {
		t.Fatal("weak secret accepted")
	}
}

func TestNotificationDecision(t *testing.T) {
	p, _ := fixture()
	p.jobs = make(chan event, 1)
	msg := model.PushNotification{PostId: testPostID, Type: model.PushTypeMessage, Message: "server preview", ChannelName: "Team"}
	original := msg
	notify := func(m *model.PushNotification, user string) {
		t.Helper()
		if replacement, reason := p.NotificationWillBePushed(m, user); replacement != nil || reason != "" {
			t.Fatal("changed the official delivery decision")
		}
	}
	notify(&msg, "owner")
	p.config.Store(testConfig("https://example.org"))
	notify(nil, "owner")
	notify(&model.PushNotification{Type: model.PushTypeClear, PostId: "other"}, "owner")
	notify(&msg, "")
	calls := msg
	calls.SubType = model.PushSubTypeCalls
	notify(&calls, "owner")
	calls.Transport = model.PushTransportVoIP
	notify(&calls, "owner")
	calls.SubType = ""
	notify(&calls, "owner")
	if len(p.jobs) != 0 {
		t.Fatal("enqueued a disabled or unsupported event")
	}
	notify(&msg, "owner")
	if msg != original {
		t.Fatal("modified original notification")
	}
	msg.Message = "changed by another plugin"
	notify(&msg, "owner")
	if p.dropped.Load() != 1 {
		t.Fatal("full queue did not drop immediately")
	}
	first := <-p.jobs
	if first.preview == nil || *first.preview != (preview{"Team", "server preview"}) {
		t.Fatal("wrong preview")
	}
	msg.IsIdLoaded = true
	notify(&msg, "owner")
	second := <-p.jobs
	if second.postID != testPostID || second.preview != nil || second.ID != first.ID {
		t.Fatal("ID-only message exposed text or changed identity")
	}
	notify(&msg, "other")
	if (<-p.jobs).ID == first.ID {
		t.Fatal("notification ID shared across accounts")
	}
	msg.IsIdLoaded = false
	msg.Message = strings.Repeat("я", 1025)
	notify(&msg, "owner")
	if (<-p.jobs).preview != nil {
		t.Fatal("oversized preview forwarded")
	}
}

func TestServiceBoundary(t *testing.T) {
	var redirected atomic.Bool
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { redirected.Store(true) }))
	defer destination.Close()
	for _, tc := range []struct {
		code, want int
		delay      time.Duration
	}{
		{204, 204, 0}, {307, 307, 0}, {400, 400, 0}, {401, 401, 0}, {410, 410, 0}, {502, 502, 0}, {503, 503, 15 * time.Second}, {429, 503, 15 * time.Second},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var data map[string]any
			if r.Method != "POST" || r.URL.Path != "/v1/android" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("x", 32) ||
				json.NewDecoder(r.Body).Decode(&data) != nil || len(data) != 4 || data["post_id"] != testPostID || data["registration_id"] != (device{Binding: "hidden"}).registrationID() ||
				data["event_id"] != "opaque" || data["token"] != "phone" {
				t.Error("unexpected request")
			}
			w.Header().Set("Location", destination.URL)
			w.Header().Set("Retry-After", "15")
			w.WriteHeader(tc.code)
		}))
		status, delay := send(t.Context(), testConfig(srv.URL), event{ID: "opaque", postID: testPostID}, device{installation: android("phone"), Binding: "hidden"})
		srv.Close()
		if status != tc.want || delay != tc.delay {
			t.Errorf("%d returned %d and %v", tc.code, status, delay)
		}
	}
	if redirected.Load() {
		t.Fatal("followed redirect with device credentials")
	}
}

func TestRetryRechecksRegistration(t *testing.T) {
	p, api := fixture()
	p.pending = make(chan struct{}, 1)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(503)
	}))
	defer srv.Close()
	p.config.Store(testConfig(srv.URL))
	s := api.sessions["login"]
	before := time.Now().Add(-time.Second)
	if _, err := p.register(s, android("old")); err != nil {
		t.Fatal(err)
	}
	p.dispatch(t.Context(), event{user: s.UserId, created: before})
	if calls.Load() != 0 {
		t.Fatal("sent earlier message to a new login")
	}
	p.dispatch(t.Context(), event{user: s.UserId, created: time.Now()})
	if _, err := p.register(s, android("replacement")); err != nil {
		t.Fatal(err)
	}
	p.workers.Wait()
	if calls.Load() != 1 || len(p.pending) != 0 {
		t.Fatal("sent stale retry or leaked slot")
	}
}

func TestStopCancelsBackoff(t *testing.T) {
	p, api := fixture()
	received := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(503)
		received <- struct{}{}
	}))
	defer srv.Close()
	p.config.Store(testConfig(srv.URL))
	if _, err := p.register(api.sessions["login"], android("phone")); err != nil {
		t.Fatal(err)
	}
	if err := p.OnActivate(); err != nil {
		t.Fatal(err)
	}
	p.NotificationWillBePushed(&model.PushNotification{PostId: testPostID, Type: model.PushTypeMessage}, "owner")
	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("no attempt")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- p.OnDeactivate() }()
	select {
	case err := <-stopped:
		if err != nil || len(p.pending) != 0 {
			t.Fatal("incomplete shutdown")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown waited for retry")
	}
}

type unavailableSessions struct{ *fakeAPI }

func (a unavailableSessions) GetSession(string) (*model.Session, *model.AppError) {
	return nil, &model.AppError{Id: "app.session.get.app_error", StatusCode: http.StatusBadRequest}
}

func TestUnavailableSessionIsNotDeleted(t *testing.T) {
	p, api := fixture()
	p.SetAPI(unavailableSessions{api})
	p.config.Store(testConfig("https://example.invalid"))
	s := api.sessions["login"]
	if _, err := p.register(s, android("phone")); err != nil {
		t.Fatal(err)
	}
	p.dispatch(t.Context(), event{user: s.UserId, created: time.Now()})
	d, _, err := p.load(s.UserId)
	if err != nil || d[s.Id].Token != "phone" {
		t.Fatal("lookup failure removed a registration")
	}
}

func TestEscapedPreviewFallsBackToGeneric(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data map[string]string
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&data) != nil ||
			len(data) != 4 || data["post_id"] != testPostID || data["registration_id"] != (device{Binding: "hidden"}).registrationID() ||
			data["token"] != "phone" || data["event_id"] != "abcdefghijklmnop" {
			t.Error("oversized request did not fall back to the same generic event")
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	e := event{ID: "abcdefghijklmnop", postID: testPostID, preview: &preview{"Channel", strings.Repeat("&", 1500)}}
	if status, _ := send(t.Context(), testConfig(srv.URL), e, device{installation: android("phone"), Binding: "hidden"}); status != 204 {
		t.Fatalf("delivery returned %d", status)
	}
}

func TestBothRetriesShareOneSlot(t *testing.T) {
	p, api := fixture()
	p.pending = make(chan struct{}, 1)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	p.config.Store(testConfig(srv.URL))
	s := api.sessions["login"]
	if _, err := p.register(s, android("phone")); err != nil {
		t.Fatal(err)
	}
	p.dispatch(t.Context(), event{user: s.UserId, created: time.Now()})
	p.workers.Wait()
	if calls.Load() != 3 || len(p.pending) != 0 || p.dropped.Load() != 0 {
		t.Fatal("expected three attempts with a single reservation")
	}
}

func TestWebhookPreview(t *testing.T) {
	p, _ := fixture()
	p.config.Store(testConfig("https://example.org"))
	p.jobs = make(chan event, 1)
	msg := model.PushNotification{
		Type: model.PushTypeMessage, PostId: testPostID, ChannelName: "@owner", ChannelType: model.ChannelTypeDirect,
		SenderName: "Builds", Message: "ready", FromWebhook: "true", OverrideUsername: " Builds ",
		OverrideIconURL: "https://example.invalid/icon.png", SenderId: "owner",
	}
	checkPreview := func(m model.PushNotification, want *preview) {
		t.Helper()
		original := m
		p.NotificationWillBePushed(&m, "recipient")
		got := (<-p.jobs).preview
		if m != original || (got == nil) != (want == nil) || got != nil && *got != *want {
			t.Error("unexpected webhook preview or changed official notification")
		}
	}
	checkPreview(msg, &preview{"Builds", "ready"})
	hidden := msg
	hidden.IsIdLoaded = true
	checkPreview(hidden, nil)
	regular := msg
	regular.FromWebhook = ""
	checkPreview(regular, &preview{"@owner", "ready"})
	for _, override := range []string{"", "  "} {
		disabled := msg
		disabled.OverrideUsername = override
		disabled.SenderName = "@owner"
		checkPreview(disabled, &preview{"@owner", "ready"})
	}
	msg.ChannelType = model.ChannelTypeOpen
	msg.ChannelName, msg.Message = "Releases", "Builds: ready"
	checkPreview(msg, &preview{"Releases", "Builds: ready"})
}

func TestGoneRetiresDevice(t *testing.T) {
	p, api := fixture()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusGone)
	}))
	defer srv.Close()
	p.config.Store(testConfig(srv.URL))
	s := api.sessions["login"]
	if _, err := p.register(s, android("phone")); err != nil {
		t.Fatal(err)
	}
	// Dispatch processes a terminal response and its CAS synchronously.
	p.dispatch(t.Context(), event{user: s.UserId, created: time.Now(), ID: "first"})
	d, _, err := p.load(s.UserId)
	if err != nil || len(d) != 0 {
		t.Fatal("410 did not remove the rejected registration")
	}
	p.dispatch(t.Context(), event{user: s.UserId, created: time.Now(), ID: "next"})
	if calls.Load() != 1 {
		t.Fatal("retired device received another request")
	}
}

type sessionLookup struct {
	*fakeAPI
	onLookup func()
}

func (a sessionLookup) GetSession(id string) (*model.Session, *model.AppError) {
	a.onLookup()
	return a.fakeAPI.GetSession(id)
}

func TestRegistrationChangesDuringSessionCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("dispatched after registration changed")
		w.WriteHeader(204)
	}))
	defer srv.Close()
	for _, replacement := range []string{"", "replacement"} {
		p, api := fixture()
		s := api.sessions["login"]
		p.config.Store(testConfig(srv.URL))
		if _, err := p.register(s, android("original")); err != nil {
			t.Fatal(err)
		}
		p.SetAPI(sessionLookup{api, func() {
			if _, err := p.register(s, android(replacement)); err != nil {
				t.Fatal(err)
			}
		}})
		p.dispatch(t.Context(), event{user: s.UserId, created: time.Now(), ID: "first"})
	}
}

func TestRetryExpiresDuringSessionCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("expired retry reached the service")
		w.WriteHeader(204)
	}))
	defer srv.Close()
	synctest.Test(t, func(t *testing.T) {
		p, api := fixture()
		s := api.sessions["login"]
		p.config.Store(testConfig(srv.URL))
		if _, err := p.register(s, android("phone")); err != nil {
			t.Fatal(err)
		}
		d, _, err := p.load(s.UserId)
		if err != nil {
			t.Fatal(err)
		}
		checked := false
		p.SetAPI(sessionLookup{api, func() {
			checked = true
			time.Sleep(time.Second)
		}})
		e := event{user: s.UserId, created: time.Now(), ID: "first"}
		time.Sleep(maxAge - time.Millisecond)
		p.deliver(t.Context(), e, s.Id, d[s.Id], 1)
		if !checked {
			t.Fatal("retry did not enter session lookup")
		}
	})
}

func TestAccountHandoffStopsPendingAndNewDeliveries(t *testing.T) {
	p, api := fixture()
	p.pending = make(chan struct{}, 1)
	first := api.sessions["login"]
	second := &model.Session{Id: "other", UserId: "next"}
	api.sessions[second.Id] = second
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	p.config.Store(testConfig(srv.URL))
	put := func(s *model.Session) device {
		t.Helper()
		if _, err := p.register(s, android("phone")); err != nil {
			t.Fatal(err)
		}
		d, _, err := p.load(s.UserId)
		if err != nil || !p.owns(d[s.Id]) {
			t.Fatal("registration did not claim installation")
		}
		return d[s.Id]
	}
	old := put(first)
	p.dispatch(t.Context(), event{user: first.UserId, created: time.Now(), ID: "retry"})
	current := put(second)
	p.dispatch(t.Context(), event{user: first.UserId, created: time.Now(), ID: "after-switch"})
	p.workers.Wait()
	if calls.Load() != 1 || p.owns(old) {
		t.Fatal("old session still delivered")
	}
	if err := p.retire(first.UserId, first.Id, old); err != nil || !p.owns(current) {
		t.Fatal("old rejection cleared the new owner")
	}
	p.dispatch(t.Context(), event{user: second.UserId, created: time.Now(), ID: "new"})
	if calls.Load() != 2 {
		t.Fatal("new login could not deliver")
	}
	again := put(first)
	if _, err := p.register(second, installation{}); err != nil || !p.owns(again) || p.owns(old) || p.owns(current) {
		t.Fatal("stale logout or retry crossed the handoff")
	}
}

func TestUnsupportedPlatformNeverReachesRelay(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected delivery") }))
	defer srv.Close()
	for _, platform := range []string{"", "ios", "../android"} {
		d := device{installation: installation{Platform: platform, Token: "phone"}, Binding: "hidden"}
		if status, _ := send(t.Context(), testConfig(srv.URL), event{ID: "opaque", postID: testPostID}, d); status != http.StatusBadRequest {
			t.Fatal("unsupported platform accepted")
		}
	}
}
