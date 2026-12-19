// Command plugin is a test-only observer for disposable Mattermost instances.
package main

import (
	"fmt"
	"net/http"
	"sync"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
)

type observation struct{ user, post string }

type probe struct {
	plugin.MattermostPlugin
	mu     sync.Mutex
	recent [64]observation
	next   int
}

func (p *probe) NotificationWillBePushed(msg *model.PushNotification, userID string) (*model.PushNotification, string) {
	if msg != nil && msg.Type == model.PushTypeMessage && msg.PostId != "" && userID != "" {
		p.mu.Lock()
		p.recent[p.next] = observation{userID, msg.PostId}
		p.next = (p.next + 1) % len(p.recent)
		p.mu.Unlock()
	}
	return nil, ""
}

// Report only the caller's own events. Never store message content or device tokens.
func (p *probe) ServeHTTP(_ *plugin.Context, w http.ResponseWriter, r *http.Request) {
	user := r.Header.Get("Mattermost-User-Id")
	if user == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	target := observation{user, r.URL.Query().Get("post")}
	p.mu.Lock()
	count := 0
	for _, event := range p.recent {
		if event == target {
			count++
		}
	}
	p.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	_, _ = fmt.Fprint(w, count)
}

func main() { plugin.ClientMain(&probe{}) }
