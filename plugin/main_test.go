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
	if !bytes.Equal(a.records[key], old) {
		return false, nil
	}
	a.records[key] = next
	return true, nil
}
func (a *fakeAPI) KVCompareAndDelete(key string, old []byte) (bool, *model.AppError) {
	return a.KVCompareAndSet(key, old, nil)
}

func fixture() (*pushPlugin, *fakeAPI) {
	api := &fakeAPI{sessions: map[string]*model.Session{"login": {Id: "login", UserId: "owner"}}, records: make(map[string][]byte)}
	p := &pushPlugin{}
	p.SetAPI(api)
	return p, api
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
		{"owner", "login", `{"platform":"android","token":"/topics/all"}`, 400},
		{"owner", "login", valid + valid, 400}, {"owner", "login", strings.Repeat(" ", 8192) + valid, 400},
		{"owner", "login", valid, 204},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/v1/device", strings.NewReader(tc.body))
		r.Header.Set("Mattermost-User-Id", tc.user)
		w := httptest.NewRecorder()
		p.ServeHTTP(&plugin.Context{SessionId: tc.id}, w, r)
		if w.Code != tc.status || w.Body.Len() != 0 {
			t.Errorf("want %d with empty body, got %d", tc.status, w.Code)
		}
	}
}

func TestRegistrations(t *testing.T) {
	p, a := fixture()
	first := a.sessions["login"]
	second := &model.Session{Id: "second", UserId: "owner"}
	put := func(s *model.Session, token string) {
		if err := p.register(s, token); err != nil {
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
	if read()[first.Id] != old {
		t.Fatal("repeat changed registration")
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
	if err := p.update(s.UserId, func(d devices) bool {
		for i := range maxDevices {
			id := strconv.Itoa(i)
			d[id] = device{Token: id, Registered: int64(i)}
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.register(s, "new"); err != nil {
		t.Fatal(err)
	}
	d, _, err := p.load(s.UserId)
	if err != nil || len(d) != maxDevices || d["0"].Token != "" || d[s.Id].Token != "new" {
		t.Fatal("new login did not replace the oldest registration")
	}
}
