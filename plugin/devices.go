package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

type device struct {
	Token      string
	Binding    string
	Registered int64
}

type devices map[string]device // Mattermost session ID -> Android installation

type registry struct {
	Revision string
	Devices  devices
}

const maxDevices = 64

var errStorage = errors.New("device registry unavailable")

func (p *pushPlugin) load(user string) (devices, []byte, error) {
	raw, err := p.API.KVGet("devices:" + user)
	if err != nil {
		return nil, nil, errStorage
	}
	if raw == nil {
		return make(devices), nil, nil
	}
	var row registry
	if json.Unmarshal(raw, &row) != nil || row.Devices == nil {
		return nil, nil, errStorage
	}
	return row.Devices, raw, nil
}

// A user's registrations share one CAS key so a token can move between logins
// without losing concurrent updates from other devices or cluster nodes.
func (p *pushPlugin) update(user string, change func(devices)) error {
	key := "devices:" + user
	for range 8 {
		d, raw, err := p.load(user)
		if err != nil {
			return err
		}
		change(d)
		// Even a no-op must compare against the writer. A replica may have
		// missed a PUT, and MySQL can report zero rows for identical updates.
		next, err := json.Marshal(registry{Revision: rand.Text(), Devices: d})
		if err != nil {
			return errStorage
		}
		ok, appErr := p.API.KVCompareAndSet(key, raw, next)
		if appErr != nil {
			return errStorage
		}
		if ok {
			return nil
		}
	}
	return errStorage
}

// A token has one active binding across all accounts on this server.
// A random generation prevents an A -> B -> A switch reviving old retries.
func bindingKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "binding:" + hex.EncodeToString(sum[:])
}

func (p *pushPlugin) owns(d device) bool {
	b, err := p.API.KVGet(bindingKey(d.Token))
	return err == nil && d.Binding != "" && string(b) == d.Binding
}

func (p *pushPlugin) release(d device) {
	if d.Binding != "" {
		// Once the session row is gone, the opaque marker cannot authorize
		// delivery on its own. Never clear a newer registration's marker.
		if _, err := p.API.KVCompareAndDelete(bindingKey(d.Token), []byte(d.Binding)); err != nil {
			p.API.LogWarn("Cannot clean up inactive device binding")
		}
	}
}

// Keep the internal ownership marker out of client and provider payloads.
func (d device) registrationID() string {
	sum := sha256.Sum256([]byte("ummka-push:" + d.Binding))
	return hex.EncodeToString(sum[:])
}

func (p *pushPlugin) register(s *model.Session, token string) (string, error) {
	var previous []byte
	if token != "" {
		var err *model.AppError
		previous, err = p.API.KVGet(bindingKey(token))
		if err != nil {
			return "", errStorage
		}
	}
	var next, removed device
	err := p.update(s.UserId, func(d devices) {
		removed = d[s.Id]
		if token == "" {
			delete(d, s.Id)
			return
		}
		if removed.Token == token && removed.Binding != "" && removed.Binding == string(previous) {
			next = removed
			return
		}
		for id, other := range d {
			if other.Token == token {
				delete(d, id)
			}
		}
		// Mattermost reports revoked sessions and store outages alike.
		// Bound the registry on new logins, never on a failed lookup.
		if len(d) >= maxDevices && removed.Token == "" {
			var oldest string
			for id, other := range d {
				if oldest == "" || other.Registered < d[oldest].Registered {
					oldest = id
				}
			}
			removed = d[oldest]
			delete(d, oldest)
		}
		next = device{Token: token, Binding: rand.Text(), Registered: time.Now().UnixNano()}
		d[s.Id] = next
	})
	if err != nil {
		return "", err
	}
	if removed.Token != token {
		p.release(removed)
	}
	if token == "" {
		return "", nil
	}
	if next.Binding == string(previous) {
		// A repeated PUT must still detect a concurrent handoff. Avoid
		// asking the SQL driver to update a marker to its current value.
		if !p.owns(next) {
			return "", errStorage
		}
		return next.registrationID(), nil
	}
	// Publish only after saving the session. A concurrent takeover or
	// failed write leaves the staged registration unable to send.
	ok, appErr := p.API.KVCompareAndSet(bindingKey(token), previous, []byte(next.Binding))
	if appErr != nil || !ok {
		return "", errStorage
	}
	return next.registrationID(), nil
}

// A delayed rejection must not delete a replacement or a later re-registration.
func (p *pushPlugin) retire(user, id string, old device) error {
	err := p.update(user, func(d devices) {
		if d[id] == old {
			delete(d, id)
		}
	})
	if err == nil {
		p.release(old)
	}
	return err
}
