package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

type configuration struct {
	ServiceURL string
	Secret     string
}

func (c configuration) valid() bool {
	u, err := url.Parse(c.ServiceURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	secure := u.Scheme == "https" || (u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"))
	return secure && len(c.Secret) >= 32 && !strings.ContainsAny(c.Secret, " \t\r\n")
}

func (p *pushPlugin) OnConfigurationChange() error {
	var c configuration
	if err := p.API.LoadPluginConfiguration(&c); err != nil {
		p.config.Store(nil)
		return errors.New("cannot load delivery configuration")
	}
	c.ServiceURL = strings.TrimRight(c.ServiceURL, "/")
	if !c.valid() {
		p.config.Store(nil)
		if c.Secret == "" && c.ServiceURL == "" {
			return nil
		}
		return errors.New("invalid delivery URL or secret")
	}
	p.config.Store(&c)
	return nil
}

type preview struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type event struct {
	user    string
	postID  string
	created time.Time
	ID      string
	preview *preview
}

func (p *pushPlugin) OnActivate() error {
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.jobs = make(chan event, 256)
	p.pending = make(chan struct{}, 128)
	for range 4 {
		p.workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case e := <-p.jobs:
					if n := p.dropped.Swap(0); n != 0 {
						p.API.LogWarn("Push queue full", "dropped", n)
					}
					p.dispatch(ctx, e)
				}
			}
		})
	}
	return nil
}

func (p *pushPlugin) OnDeactivate() error {
	p.cancel()
	p.workers.Wait()
	return nil
}

func (p *pushPlugin) NotificationWillBePushed(msg *model.PushNotification, userID string) (*model.PushNotification, string) {
	// Other plugins also send "message" alerts, including incoming Calls.
	if msg == nil || msg.Type != model.PushTypeMessage || msg.SubType != "" || msg.Transport != model.PushTransportStandard {
		return nil, ""
	}
	if !model.IsValidId(msg.PostId) || userID == "" || p.config.Load() == nil {
		return nil, ""
	}
	sum := sha256.Sum256([]byte(userID + ":" + msg.PostId))
	e := event{user: userID, postID: msg.PostId, created: time.Now(), ID: hex.EncodeToString(sum[:])}
	// Only copy content already prepared by Mattermost for the push provider.
	title := msg.ChannelName
	// In a DM, ChannelName identifies the webhook owner. Mattermost
	// supplies OverrideUsername only when the server permits it.
	if msg.ChannelType == model.ChannelTypeDirect && msg.FromWebhook == "true" && strings.TrimSpace(msg.OverrideUsername) != "" {
		title = strings.TrimSpace(msg.OverrideUsername)
	}
	if title == "" {
		title = msg.SenderName
	}
	if !msg.IsIdLoaded && strings.TrimSpace(title) != "" && len(title) <= 512 && strings.TrimSpace(msg.Message) != "" && len(msg.Message) <= 2048 {
		e.preview = &preview{Title: title, Body: msg.Message}
	}
	select {
	case p.jobs <- e:
	default:
		p.dropped.Add(1)
	}
	return nil, ""
}

const maxAge = 5 * time.Minute

func (p *pushPlugin) dispatch(ctx context.Context, e event) {
	if ctx.Err() != nil || time.Since(e.created) >= maxAge {
		return
	}
	devices, _, err := p.load(e.user)
	if err != nil {
		p.API.LogWarn("Cannot read push registrations")
		return
	}
	for id, d := range devices {
		if d.Registered <= e.created.UnixNano() {
			p.deliver(ctx, e, id, d, 0)
		}
	}
}

func (p *pushPlugin) deliver(ctx context.Context, e event, id string, d device, attempt int) {
	if p.config.Load() == nil || ctx.Err() != nil || time.Since(e.created) >= maxAge {
		return
	}
	s, status := p.session(e.user, id)
	if status != 0 {
		if status == http.StatusUnauthorized {
			p.removeRejected(e.user, id, d)
		}
		return
	}
	if s.Props[model.SessionPropDeviceNotificationDisabled] == "true" {
		return
	}
	current, _, err := p.load(e.user)
	c := p.config.Load()
	if err != nil || current[id] != d || !p.owns(d) {
		return
	}
	if c == nil || ctx.Err() != nil || time.Since(e.created) >= maxAge {
		return
	}
	attemptCtx, cancel := context.WithDeadline(ctx, e.created.Add(maxAge))
	status, delay := send(attemptCtx, c, e, d)
	cancel()
	switch status {
	case http.StatusNoContent:
		return
	case http.StatusGone:
		p.removeRejected(e.user, id, d)
	case http.StatusServiceUnavailable:
		if attempt >= 2 || time.Since(e.created)+delay >= maxAge {
			p.API.LogWarn("Push retries exhausted")
			return
		}
		// Hold one reservation for the entire retry sequence. Only the
		// first attempt runs on a queue worker, which must not wait.
		retry := func() {
			select {
			case <-ctx.Done():
			case <-time.After(delay):
				p.deliver(ctx, e, id, d, attempt+1)
			}
		}
		if attempt > 0 {
			retry()
			return
		}
		select {
		case p.pending <- struct{}{}:
			p.workers.Go(func() {
				defer func() { <-p.pending }()
				retry()
			})
		default:
			p.dropped.Add(1)
		}
	default:
		p.API.LogWarn("Push service rejected request", "status", status)
	}
}

func (p *pushPlugin) removeRejected(user, id string, d device) {
	if err := p.retire(user, id, d); err != nil {
		p.API.LogWarn("Cannot remove rejected push registration")
	}
}

var client = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func send(ctx context.Context, c *configuration, e event, d device) (int, time.Duration) {
	route := d.route()
	if route == "" {
		return http.StatusBadRequest, 0
	}
	data := struct {
		Token          string   `json:"token"`
		EventID        string   `json:"event_id"`
		PostID         string   `json:"post_id"`
		RegistrationID string   `json:"registration_id"`
		Preview        *preview `json:"preview,omitempty"`
	}{d.Token, e.ID, e.postID, d.registrationID(), e.preview}
	payload, err := json.Marshal(data)
	// JSON escaping can exceed the service limit even for a short preview.
	if len(payload) > 8192 && data.Preview != nil {
		data.Preview = nil
		payload, err = json.Marshal(data)
	}
	if err != nil || len(payload) > 8192 {
		return http.StatusBadRequest, 0
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ServiceURL+route, bytes.NewReader(payload))
	if err != nil {
		return http.StatusBadRequest, 0
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Secret)
	resp, err := client.Do(req)
	if err != nil {
		return http.StatusServiceUnavailable, 10 * time.Second
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout {
		seconds, err := strconv.ParseUint(resp.Header.Get("Retry-After"), 10, 32)
		if err != nil || seconds == 0 {
			seconds = 10
		}
		return http.StatusServiceUnavailable, time.Duration(seconds) * time.Second
	}
	return resp.StatusCode, 0
}
