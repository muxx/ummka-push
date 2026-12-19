package main

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

type device struct {
	Token      string
	Registered int64
}

type devices map[string]device // Mattermost session ID -> Android installation

const maxDevices = 64

var errStorage = errors.New("device registry unavailable")

func (p *pushPlugin) load(user string) (devices, []byte, error) {
	raw, err := p.API.KVGet("devices:" + user)
	if err != nil {
		return nil, nil, errStorage
	}
	d := make(devices)
	if raw != nil && (json.Unmarshal(raw, &d) != nil || d == nil) {
		return nil, nil, errStorage
	}
	return d, raw, nil
}

// A user's registrations share one CAS key so a token can move between logins
// without losing concurrent updates from other devices or cluster nodes.
func (p *pushPlugin) update(user string, change func(devices) bool) error {
	key := "devices:" + user
	for range 8 {
		d, raw, err := p.load(user)
		if err != nil {
			return err
		}
		if !change(d) {
			return nil
		}
		var ok bool
		var appErr *model.AppError
		if len(d) == 0 {
			ok, appErr = p.API.KVCompareAndDelete(key, raw)
		} else {
			next, err := json.Marshal(d)
			if err != nil {
				return errStorage
			}
			ok, appErr = p.API.KVCompareAndSet(key, raw, next)
		}
		if appErr != nil {
			return errStorage
		}
		if ok {
			return nil
		}
	}
	return errStorage
}

func (p *pushPlugin) register(s *model.Session, token string) error {
	return p.update(s.UserId, func(d devices) bool {
		current := d[s.Id]
		if token == "" {
			delete(d, s.Id)
			return current.Token != ""
		}
		if current.Token == token {
			return false
		}
		for id, other := range d {
			if other.Token == token {
				delete(d, id)
			}
		}
		// Mattermost reports revoked sessions and store outages alike.
		// Bound the registry on new logins, never on a failed lookup.
		if len(d) >= maxDevices && current.Token == "" {
			var oldest string
			for id, other := range d {
				if oldest == "" || other.Registered < d[oldest].Registered {
					oldest = id
				}
			}
			delete(d, oldest)
		}
		d[s.Id] = device{Token: token, Registered: time.Now().UnixNano()}
		return true
	})
}

// A delayed rejection must not delete a replacement or a later re-registration.
func (p *pushPlugin) retire(user, id string, old device) error {
	return p.update(user, func(d devices) bool {
		if d[id] != old {
			return false
		}
		delete(d, id)
		return true
	})
}
