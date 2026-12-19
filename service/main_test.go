package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

const requestBody = `{"token":"installation","event_id":"abcdefghijklmnop"}`

func TestAccess(t *testing.T) {
	key := rand.Text()
	h := handler(key, func(context.Context, delivery) result {
		t.Fatal("unexpected provider request")
		return result{}
	})
	for _, test := range []struct {
		auth, body string
		status     int
	}{
		{"", requestBody, 401},
		{"Bearer wrong", requestBody, 401},
		{"Bearer " + key, `{}`, 400},
		{"Bearer " + key, `{"token":"installation","event_id":"bad"}`, 400},
		{"Bearer " + key, `{"token":"a","event_id":"abcdefghijklmnop","message":"extra"}`, 400},
		{"Bearer " + key, requestBody + requestBody, 400},
		{"Bearer " + key, `{"token":"installation","event_id":"abcdefghijklmnop","post_id":""}`, 400},
		{"Bearer " + key, `{"token":"installation","event_id":"abcdefghijklmnop","registration_id":null}`, 400},
		{"Bearer " + key, `{"token":"installation","event_id":"abcdefghijklmnop","post_id":"","registration_id":""}`, 400},
		{"Bearer " + key, `{"token":"installation","event_id":"abcdefghijklmnop","post_id":null,"registration_id":null}`, 400},
		{"Bearer " + key, `{"token":"installation","event_id":"abcdefghijklmnop","preview":{"title":"Secret"}}`, 400},
		{"Bearer " + key, strings.Repeat(" ", 8192) + requestBody, 400},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/android", strings.NewReader(test.body))
		req.Header.Set("Authorization", test.auth)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != test.status || w.Body.Len() != 0 {
			t.Errorf("want %d with empty body, got %d", test.status, w.Code)
		}
	}
}

func TestDelivery(t *testing.T) {
	key := rand.Text()
	for _, test := range []struct {
		name        string
		code        int
		body, delay string
		want        int
		retry       string
	}{
		{"delivered", 200, `{"name":"projects/ummka-app/messages/123"}`, "", 204, ""},
		{"unknown device", 404, `{"error":{"details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"UNREGISTERED"}]}}`, "", 410, ""},
		{"unknown project", 404, `{"error":{"message":"private"}}`, "", 502, ""},
		{"invalid request", 400, `{"error":{"message":"invalid"}}`, "", 502, ""},
		{"malformed success", 200, "{}", "", 502, ""},
		{"redirect", 307, "", "", 502, ""},
		{"credentials", 403, "", "", 502, ""},
		{"network", 0, "", "", 503, "10"},
		{"overloaded", 503, "", "120", 503, "120"},
		{"quota", 429, "", "3", 503, "60"},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.String() != "https://fcm.googleapis.com/v1/projects/ummka-app/messages:send" || req.Method != http.MethodPost || req.Header.Get("Authorization") != "" {
					t.Fatal("unexpected upstream request")
				}
				body, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				const expected = `{"message":{"android":{"priority":"high","restricted_package_name":"muxx.ummka","ttl":"300s"},"data":{"event_id":"abcdefghijklmnop","type":"message"},"token":"installation"}}`
				if string(body) != expected {
					t.Fatal("unexpected FCM payload")
				}
				if test.code == 0 {
					return nil, errors.New("connection failed")
				}
				return &http.Response{StatusCode: test.code, Body: io.NopCloser(strings.NewReader(test.body)), Header: http.Header{"Retry-After": {test.delay}, "Location": {"https://example.org"}}}, nil
			})}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/android", strings.NewReader(requestBody))
			req.Header.Set("Authorization", "Bearer "+key)
			w := httptest.NewRecorder()
			handler(key, fcm(client, "ummka-app")).ServeHTTP(w, req)
			if calls != 1 || w.Code != test.want || w.Header().Get("Retry-After") != test.retry || w.Body.Len() != 0 {
				t.Errorf("%d calls, status %d, retry %q", calls, w.Code, w.Header().Get("Retry-After"))
			}
		})
	}
}

func TestRetryDate(t *testing.T) {
	after := time.Now().UTC().Add(2 * time.Minute).Format(http.TimeFormat)
	response := &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {after}}, Body: http.NoBody}
	if got := classify(response).retryAfter; got != "120" && got != "119" && got != "121" {
		t.Errorf("delay %s", got)
	}
}

func TestApprovedPreview(t *testing.T) {
	var request struct {
		Message struct{ Data map[string]string }
	}
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"name":"ok"}`))}, nil
	})}
	d := delivery{EventID: "abcdefghijklmnop", Token: "device", Preview: &preview{Title: "Team", Body: "Hello"}}
	if !d.valid() || fcm(client, "ummka-app")(t.Context(), d).status != 204 {
		t.Fatal("valid preview rejected")
	}
	data := request.Message.Data
	if data["preview_title"] != "Team" || data["preview_body"] != "Hello" || data["event_id"] != d.EventID {
		t.Fatal("missing preview fields")
	}
	d.Preview.Body = strings.Repeat("я", 1025)
	if d.valid() {
		t.Fatal("oversized UTF-8 preview accepted")
	}
}

func TestDestination(t *testing.T) {
	const post = "abcdefghijklmnopqrstuvwxyz"
	registration := strings.Repeat("a", 64)
	for _, pair := range [][2]string{{post, ""}, {"", registration}, {post, strings.Repeat("x", 64)}, {"https://example.org", registration}} {
		if (delivery{Token: "device", EventID: "abcdefghijklmnop", PostID: routeID(pair[0]), RegistrationID: routeID(pair[1])}).valid() {
			t.Fatal("invalid destination accepted")
		}
	}
	var payload struct {
		Message struct{ Data map[string]string }
	}
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"name":"ok"}`))}, nil
	})}
	key := rand.Text()
	h := handler(key, fcm(client, "ummka-app"))
	for _, id := range []string{post, "Я" + post[2:], "Ⅷ" + post[3:], "Я" + post[1:], "!" + post[1:]} {
		d := delivery{Token: "device", EventID: "abcdefghijklmnop", PostID: routeID(id), RegistrationID: routeID(registration)}
		body, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/android", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		payload.Message.Data = nil
		h.ServeHTTP(w, req)
		data := payload.Message.Data
		if !model.IsValidId(id) {
			if w.Code != 400 || data != nil {
				t.Fatal("invalid ID reached the provider")
			}
			continue
		}
		if w.Code != 204 || len(data) != 4 || data["registration_id"] != registration || data["post_id"] != id || data["type"] != "message" || data["event_id"] != d.EventID {
			t.Fatal("invalid ID-only payload")
		}
	}
}

func TestEnabledDeliveryRoutes(t *testing.T) {
	key := rand.Text()
	h := handler(key, func(context.Context, delivery) result { t.Fatal("unexpected Android delivery"); return result{} })
	for _, path := range []string{"/v1/ios", "/v1/unknown", "/v1/android/extra"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(requestBody))
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 404 {
			t.Errorf("%s returned %d", path, w.Code)
		}
	}
}

func TestAndroidConfiguration(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", t.TempDir()+"/missing.json")
	const invalidProject = "set UMMKA_FIREBASE_PROJECT to a Firebase project ID"
	for _, tc := range []struct{ project, want string }{
		{"", invalidProject},
		{"bad/project", invalidProject},
		{"valid-project", "application default credentials unavailable for Firebase"},
	} {
		if _, err := newAndroidSender(tc.project); err == nil || err.Error() != tc.want {
			t.Errorf("project %q: got %v, want %q", tc.project, err, tc.want)
		}
	}
}
