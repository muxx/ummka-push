// Command service accepts mobile delivery attempts from one trusted Mattermost installation.
package main

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
)

var (
	postID         = regexp.MustCompile(`^[\p{L}\p{N}]+$`)
	registrationID = regexp.MustCompile(`^[a-f0-9]{64}$`)
	eventID        = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,128}$`)
)

// Preview must come from Mattermost's permitted push content, never a raw post.
type preview struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// An omitted key leaves the zero value for legacy clients. An explicit
// empty or null ID must never downgrade a routed alert to an unrouted one.
type routeID string

func (id *routeID) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil || value == "" {
		return errors.New("invalid routing ID")
	}
	*id = routeID(value)
	return nil
}

type delivery struct {
	Preview        *preview `json:"preview,omitempty"`
	Token          string   `json:"token"`
	EventID        string   `json:"event_id"`
	PostID         routeID  `json:"post_id,omitempty"`
	RegistrationID routeID  `json:"registration_id,omitempty"`
}

func (d delivery) valid() bool {
	if !eventID.MatchString(d.EventID) || d.Token == "" || len(d.Token) > 4096 || strings.ContainsAny(d.Token, " \r\n\t") {
		return false
	}
	// Older plugins send no destination. Never forward a partial route.
	if d.PostID != "" || d.RegistrationID != "" {
		// Match model.IsValidId without linking the Mattermost server into the relay.
		if len(d.PostID) != 26 || !postID.MatchString(string(d.PostID)) || !registrationID.MatchString(string(d.RegistrationID)) {
			return false
		}
	}
	// Leave room for FCM data keys and the envelope under its 4 KiB limit.
	p := d.Preview
	return p == nil || (strings.TrimSpace(p.Title) != "" && strings.TrimSpace(p.Body) != "" && len(p.Title) <= 512 && len(p.Body) <= 2048)
}

type sender func(context.Context, delivery) result

type result struct {
	status     int
	retryAfter string
}

func handler(secret string, android sender) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/android", deliveryHandler(secret, android))
	return mux
}

func deliveryHandler(secret string, send sender) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+secret)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var d delivery
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if dec.Decode(&d) != nil || dec.Decode(new(any)) != io.EOF || !d.valid() {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		outcome := send(r.Context(), d)
		if outcome.retryAfter != "" {
			w.Header().Set("Retry-After", outcome.retryAfter)
		}
		w.WriteHeader(outcome.status)
	}
}

func run() error {
	secret := os.Getenv("UMMKA_PUSH_SECRET")
	if len(secret) < 32 || strings.ContainsAny(secret, " \t\r\n") {
		return errors.New("set a random UMMKA_PUSH_SECRET of at least 32 characters")
	}
	android, err := newAndroidSender(os.Getenv("UMMKA_FIREBASE_PROJECT"))
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return serve(ctx,
		cmp.Or(os.Getenv("UMMKA_LISTEN"), "127.0.0.1:8080"),
		cmp.Or(os.Getenv("UMMKA_HEALTH_LISTEN"), "127.0.0.1:9100"),
		handler(secret, android))
}

func main() {
	if err := run(); err != nil {
		slog.New(slog.NewJSONHandler(os.Stderr, nil)).Error(err.Error())
		os.Exit(1)
	}
}
