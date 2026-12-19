// Command service accepts Android delivery attempts from one trusted Mattermost installation.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/oauth2/google"
)

const scope = "https://www.googleapis.com/auth/firebase.messaging"

var (
	projectID      = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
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

func handler(secret string, send func(context.Context, delivery) result) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/android", func(w http.ResponseWriter, r *http.Request) {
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
	})
	return mux
}

func run() error {
	project := os.Getenv("UMMKA_FIREBASE_PROJECT")
	secret := os.Getenv("UMMKA_PUSH_SECRET")
	if !projectID.MatchString(project) || len(secret) < 32 || strings.ContainsAny(secret, " \t\r\n") {
		return errors.New("set UMMKA_FIREBASE_PROJECT and a random UMMKA_PUSH_SECRET of at least 32 characters")
	}
	addr := os.Getenv("UMMKA_LISTEN")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	client, err := google.DefaultClient(context.Background(), scope)
	if err != nil {
		return errors.New("application default credentials unavailable for Firebase")
	}
	server := &http.Server{
		Addr:              addr,
		Handler:           handler(secret, fcm(client, project)),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: time.Minute, MaxHeaderBytes: 8192,
	}
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
