package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
)

type fakeAPI struct {
	plugin.API
	mu       sync.Mutex
	sessions map[string]*model.Session
	records  map[string][]byte
}

func (a *fakeAPI) GetSession(id string) (*model.Session, *model.AppError) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[id], nil
}
func (a *fakeAPI) KVGet(key string) ([]byte, *model.AppError) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.records[key], nil
}
func (a *fakeAPI) KVCompareAndSet(key string, old, next []byte) (bool, *model.AppError) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// Model a store reporting no affected rows for identical writes.
	if bytes.Equal(old, next) || !bytes.Equal(a.records[key], old) {
		return false, nil
	}
	a.records[key] = next
	return true, nil
}
func (a *fakeAPI) KVCompareAndDelete(key string, old []byte) (bool, *model.AppError) {
	return a.KVCompareAndSet(key, old, nil)
}

func android(token string) installation {
	if token == "" {
		return installation{}
	}
	return installation{Platform: "android", Token: token}
}

func fixture() (*pushPlugin, *fakeAPI) {
	api := &fakeAPI{sessions: map[string]*model.Session{"login": {Id: "login", UserId: "owner"}}, records: make(map[string][]byte)}
	p := &pushPlugin{}
	p.SetAPI(api)
	return p, api
}

// Internal registry fixtures exercise the optimistic retry loop without HTTP.
func (p *pushPlugin) register(s *model.Session, target installation) (string, error) {
	return p.registerIf(s, target, "")
}

func TestSessionBoundary(t *testing.T) {
	p, a := fixture()
	a.sessions["integration"] = &model.Session{Id: "integration", UserId: "owner", IsOAuth: true}
	a.sessions["expired"] = &model.Session{Id: "expired", UserId: "owner", ExpiresAt: 1}
	const valid = `{"platform":"android","token":"fake-token"}`
	for _, tc := range []struct {
		user, id, body string
		status         int
	}{
		{"", "login", valid, 401}, {"owner", "", valid, 401}, {"other", "login", valid, 401}, {"owner", "expired", valid, 401}, {"owner", "integration", valid, 401},
		{"owner", "login", `{"platform":"android","token":"abc","user":"other"}`, 400},
		{"owner", "login", `{"platform":"ios","token":"abc"}`, 400},
		{"owner", "login", `{"token":"abc"}`, 400},
		{"owner", "login", `{"platform":"../android","token":"abc"}`, 400},
		{"owner", "login", `{"platform":"android","token":"/topics/all"}`, 400},
		{"owner", "login", valid + valid, 400}, {"owner", "login", strings.Repeat(" ", 8192) + valid, 400},
		{"owner", "login", valid, 204},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/v1/device", strings.NewReader(tc.body))
		r.Header.Set("Mattermost-User-Id", tc.user)
		r.Header.Set("If-Match", deviceTag(nil))
		w := httptest.NewRecorder()
		p.ServeHTTP(&plugin.Context{SessionId: tc.id}, w, r)
		if w.Code != tc.status || w.Body.Len() != 0 {
			t.Errorf("want %d with empty body, got %d", tc.status, w.Code)
		}
	}
	d, _, err := p.load("owner")
	if err != nil || d["login"].installation != android("fake-token") {
		t.Fatal("HTTP registration lost platform or token")
	}
}

func TestRegistrations(t *testing.T) {
	p, a := fixture()
	first := a.sessions["login"]
	second := &model.Session{Id: "second", UserId: "owner"}
	put := func(s *model.Session, token string) {
		if _, err := p.register(s, android(token)); err != nil {
			t.Error(err)
		}
	}
	var group sync.WaitGroup
	group.Go(func() { put(first, "one") })
	group.Go(func() { put(second, "two") })
	group.Wait()
	read := func() devices {
		d, _, err := p.load("owner")
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := read()
	if len(d) != 2 {
		t.Fatal("lost concurrent registration")
	}
	old := d[first.Id]
	put(first, "one")
	if read()[first.Id] != old || !p.owns(old) {
		t.Fatal("repeat changed registration or lost ownership")
	}
	put(first, "new")
	if err := p.retire("owner", first.Id, old); err != nil || read()[first.Id].Token != "new" {
		t.Fatal("stale rejection removed replacement")
	}
	put(second, "new")
	put(first, "")
	if d = read(); len(d) != 1 || d[second.Id].Token != "new" {
		t.Fatal("token handoff failed")
	}
	put(second, "")
	if len(read()) != 0 {
		t.Fatal("logout retained registration")
	}
}

func TestNewLoginAfterRevocations(t *testing.T) {
	p, api := fixture()
	s := api.sessions["login"]
	if err := p.update(s.UserId, func(d devices) {
		for i := range maxDevices {
			id := strconv.Itoa(i)
			d[id] = device{installation: android(id), Registered: int64(i)}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.register(s, android("new")); err != nil {
		t.Fatal(err)
	}
	d, _, err := p.load(s.UserId)
	if err != nil || len(d) != maxDevices || d["0"].Token != "" || d[s.Id].Token != "new" {
		t.Fatal("new login did not replace the oldest registration")
	}
}

type staleRead struct {
	*fakeAPI
	value     []byte
	remaining int
}

func (a *staleRead) KVGet(key string) ([]byte, *model.AppError) {
	if strings.HasPrefix(key, "devices:") && a.remaining > 0 {
		a.remaining--
		return a.value, nil
	}
	return a.fakeAPI.KVGet(key)
}

func TestRegistrationConfirmsNoOpOnWriter(t *testing.T) {
	p, api := fixture()
	s := api.sessions["login"]
	if _, err := p.register(s, android("first")); err != nil {
		t.Fatal(err)
	}
	_, first, err := p.load(s.UserId)
	if err != nil {
		t.Fatal(err)
	}
	// The replica still has no row after the first PUT.
	p.SetAPI(&staleRead{fakeAPI: api, remaining: 1})
	if _, err := p.register(s, installation{}); err != nil {
		t.Fatal(err)
	}
	d, _, err := p.load(s.UserId)
	if err != nil || len(d) != 0 {
		t.Fatal("DELETE incorrectly trusted an empty replica")
	}
	// The replica still shows the original token after DELETE.
	p.SetAPI(&staleRead{fakeAPI: api, value: first, remaining: 1})
	if _, err := p.register(s, android("first")); err != nil {
		t.Fatal(err)
	}
	d, _, err = p.load(s.UserId)
	if err != nil || d[s.Id].Token != "first" {
		t.Fatal("PUT incorrectly trusted a stale registration")
	}
	p.SetAPI(&staleRead{fakeAPI: api, remaining: 20})
	if _, err := p.register(s, installation{}); err == nil {
		t.Fatal("acknowledged DELETE despite persistent replica lag")
	}
}

type handoffDuringPut struct{ *fakeAPI }

func (a handoffDuringPut) KVCompareAndSet(key string, old, next []byte) (bool, *model.AppError) {
	ok, err := a.fakeAPI.KVCompareAndSet(key, old, next)
	if ok && strings.HasPrefix(key, "devices:") {
		a.mu.Lock()
		a.records[android("phone").bindingKey()] = []byte("different-owner")
		a.mu.Unlock()
	}
	return ok, err
}

func TestRepeatDetectsConcurrentHandoff(t *testing.T) {
	p, api := fixture()
	s := api.sessions["login"]
	if _, err := p.register(s, android("phone")); err != nil {
		t.Fatal(err)
	}
	p.SetAPI(handoffDuringPut{api})
	if _, err := p.register(s, android("phone")); err == nil {
		t.Fatal("acknowledged registration after token changed owners")
	}
}

// Exercise KV isolation with a second platform before enabling its public route.
func TestPlatformBindings(t *testing.T) {
	p, a := fixture()
	first := a.sessions["login"]
	second := &model.Session{Id: "tablet", UserId: first.UserId}
	other := &model.Session{Id: "other", UserId: "other"}
	phone := android("same-token")
	tablet := installation{Platform: "ios", Token: phone.Token}
	put := func(s *model.Session, i installation) device {
		t.Helper()
		id, err := p.register(s, i)
		if err != nil {
			t.Fatal(err)
		}
		rows, _, err := p.load(s.UserId)
		d := rows[s.Id]
		if err != nil || d.installation != i || d.registrationID() != id || !p.owns(d) {
			t.Fatal("invalid stored binding")
		}
		return d
	}
	old := put(first, phone)
	apple := put(second, tablet)
	if put(first, phone) != old || !p.owns(apple) {
		t.Fatal("collision across platforms")
	}
	moved := put(other, phone)
	if p.owns(old) || !p.owns(apple) {
		t.Fatal("handoff affected the wrong platform")
	}
	replacement := put(other, tablet)
	if p.owns(moved) || p.owns(apple) || replacement.Binding == moved.Binding {
		t.Fatal("same token on new platform retained previous owner")
	}
	if err := p.retire(other.UserId, other.Id, moved); err != nil || !p.owns(replacement) {
		t.Fatal("late rejection retired new platform")
	}
	current := put(first, phone)
	if _, err := p.register(other, installation{}); err != nil || p.owns(replacement) || !p.owns(current) {
		t.Fatal("logout crossed platform boundary")
	}
}
