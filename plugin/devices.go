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

type installation struct {
	Platform string `json:"platform"`
	Token    string `json:"token"`
}

type device struct {
	installation
	Binding    string
	Registered int64
}

type devices map[string]device // Mattermost session ID -> mobile installation

type registry struct {
	Revision string
	Devices  devices
}

const maxDevices = 64

var errChanged = errors.New("device registry changed")

// Even an empty registry gets a new random revision on every successful write.
// The HTTP validator reveals neither a session ID nor the contents of the row.
func deviceTag(raw []byte) string {
	digest := sha256.Sum256(raw)
	return `"` + hex.EncodeToString(digest[:]) + `"`
}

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

// A user's registrations share one CAS key so an installation can move between logins
// without losing concurrent updates from other devices or cluster nodes.
func (p *pushPlugin) update(user string, change func(devices)) error {
	return p.updateIf(user, "", change)
}

func (p *pushPlugin) updateIf(user, expected string, change func(devices)) error {
	key := "devices:" + user
	for range 8 {
		d, raw, err := p.load(user)
		if err != nil {
			return err
		}
		if expected != "" && deviceTag(raw) != expected {
			return errChanged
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
		// Never rebase an old HTTP request on a newer registration.
		if expected != "" {
			return errChanged
		}
	}
	return errStorage
}

// A platform/token pair has one active binding across all accounts on this server.
// A random generation prevents an A -> B -> A switch reviving old retries.
func (i installation) bindingKey() string {
	sum := sha256.Sum256([]byte(i.Platform + "\x00" + i.Token))
	return "binding:" + hex.EncodeToString(sum[:])
}

func (p *pushPlugin) owns(d device) bool {
	b, err := p.API.KVGet(d.bindingKey())
	return err == nil && d.Binding != "" && string(b) == d.Binding
}

func (p *pushPlugin) release(d device) {
	if d.Binding != "" {
		// Once the session row is gone, the opaque marker cannot authorize
		// delivery on its own. Never clear a newer registration's marker.
		if _, err := p.API.KVCompareAndDelete(d.bindingKey(), []byte(d.Binding)); err != nil {
			p.API.LogWarn("Cannot clean up inactive device binding")
		}
	}
}

// Keep the internal ownership marker out of client and provider payloads.
func (d device) registrationID() string {
	sum := sha256.Sum256([]byte("ummka-push:" + d.Binding))
	return hex.EncodeToString(sum[:])
}

func (p *pushPlugin) registerIf(s *model.Session, target installation, expected string) (string, error) {
	var previous []byte
	if target.Token != "" {
		var err *model.AppError
		previous, err = p.API.KVGet(target.bindingKey())
		if err != nil {
			return "", errStorage
		}
	}
	var next, removed device
	err := p.updateIf(s.UserId, expected, func(d devices) {
		removed = d[s.Id]
		if target.Token == "" {
			delete(d, s.Id)
			return
		}
		if removed.installation == target && removed.Binding != "" && removed.Binding == string(previous) {
			next = removed
			return
		}
		for id, other := range d {
			if other.installation == target {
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
		next = device{installation: target, Binding: rand.Text(), Registered: time.Now().UnixNano()}
		d[s.Id] = next
	})
	if err != nil {
		return "", err
	}
	if removed.installation != target {
		p.release(removed)
	}
	if target.Token == "" {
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
	ok, appErr := p.API.KVCompareAndSet(target.bindingKey(), previous, []byte(next.Binding))
	if appErr != nil || !ok {
		return "", errStorage
	}
	// DELETE can win between the registry write and publication of the
	// ownership marker. Do not acknowledge or leave an orphaned marker.
	current, _, err := p.load(s.UserId)
	if err != nil {
		return "", err
	}
	if current[s.Id] != next {
		p.release(next)
		return "", errChanged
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
