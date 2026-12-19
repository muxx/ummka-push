package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

var projectID = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

func newAndroidSender(project string) (sender, error) {
	if !projectID.MatchString(project) {
		return nil, errors.New("set UMMKA_FIREBASE_PROJECT to a Firebase project ID")
	}
	client, err := googleClient()
	if err != nil {
		return nil, errors.New("application default credentials unavailable for Firebase")
	}
	return fcm(client, project), nil
}

// The plugin owns retries. Keep each attempt bounded, including provider errors.
func fcm(client *http.Client, project string) sender {
	client.Timeout = 15 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	path := "/v1/projects/" + project + "/messages:send"
	return func(ctx context.Context, d delivery) result {
		data := map[string]string{"type": "message", "event_id": d.EventID}
		if d.PostID != "" {
			data["registration_id"] = string(d.RegistrationID)
			data["post_id"] = string(d.PostID)
		}
		if d.Preview != nil {
			data["preview_title"] = d.Preview.Title
			data["preview_body"] = d.Preview.Body
		}
		payload, err := json.Marshal(map[string]any{"message": map[string]any{
			"token":   d.Token,
			"android": map[string]string{"priority": "high", "ttl": "300s", "restricted_package_name": "muxx.ummka"},
			"data":    data,
		}})
		if err != nil {
			return result{status: http.StatusInternalServerError}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://fcm.googleapis.com", bytes.NewReader(payload))
		if err != nil {
			return result{status: http.StatusInternalServerError}
		}
		req.URL.Path = path
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return result{http.StatusServiceUnavailable, "10"}
		}
		defer func() { _ = resp.Body.Close() }()
		return classify(resp)
	}
}

func classify(resp *http.Response) result {
	var body struct {
		Name  string
		Error struct {
			Details []struct {
				Type string `json:"@type"`
				Code string `json:"errorCode"`
			}
		}
	}
	err := json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&body)
	if err == nil {
		if resp.StatusCode == http.StatusOK && body.Name != "" {
			return result{status: http.StatusNoContent}
		}
		for _, detail := range body.Error.Details {
			if resp.StatusCode == http.StatusNotFound && detail.Type == "type.googleapis.com/google.firebase.fcm.v1.FcmError" && detail.Code == "UNREGISTERED" {
				return result{status: http.StatusGone}
			}
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		delay := 10
		if resp.StatusCode == http.StatusTooManyRequests {
			delay = 60
		}
		header := resp.Header.Get("Retry-After")
		if n, err := strconv.Atoi(header); err == nil {
			delay = max(delay, n)
		} else if until, err := http.ParseTime(header); err == nil {
			delay = max(delay, int(time.Until(until)/time.Second)+1)
		}
		return result{http.StatusServiceUnavailable, strconv.Itoa(delay)}
	}
	// A missing project or misconfigured credentials must never revoke a device.
	return result{status: http.StatusBadGateway}
}
