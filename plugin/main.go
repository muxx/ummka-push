// Command plugin registers Ummka devices alongside Mattermost's native push route.
package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"sync"
	"sync/atomic"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
)

type pushPlugin struct {
	plugin.MattermostPlugin
	config  atomic.Pointer[configuration]
	jobs    chan event
	pending chan struct{}
	cancel  context.CancelFunc
	workers sync.WaitGroup
	dropped atomic.Uint64
}

var fcmToken = regexp.MustCompile(`^[A-Za-z0-9_:.\-]+$`)

// Resolve only configured platforms. Never use client input as a URL path.
func (i installation) route() string {
	switch i.Platform {
	case "android":
		if len(i.Token) <= 4096 && fcmToken.MatchString(i.Token) {
			return "/v1/android"
		}
	}
	return ""
}

func (p *pushPlugin) session(user, id string) (*model.Session, int) {
	if user == "" || id == "" {
		return nil, http.StatusUnauthorized
	}
	s, err := p.API.GetSession(id)
	if err != nil {
		return nil, http.StatusServiceUnavailable
	}
	if s == nil || s.UserId != user || s.Id != id || s.IsExpired() || s.IsIntegration() || s.Local {
		return nil, http.StatusUnauthorized
	}
	return s, 0
}

func (p *pushPlugin) ServeHTTP(c *plugin.Context, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path != "/v1/device" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPut && r.Method != http.MethodDelete {
		w.Header().Set("Allow", "PUT, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s, status := p.session(r.Header.Get("Mattermost-User-Id"), c.SessionId)
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	var target installation
	if r.Method == http.MethodPut {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if dec.Decode(&target) != nil || dec.Decode(new(any)) != io.EOF ||
			target.route() == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	registration, err := p.register(s, target)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if registration != "" {
		w.Header().Set("Ummka-Push-Registration", registration)
	}
	w.WriteHeader(http.StatusNoContent)
}

func main() { plugin.ClientMain(&pushPlugin{}) }
