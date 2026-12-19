package integration

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

const server = "http://mm:8065"

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func login(t *testing.T, name string) (*model.Client4, *model.User, string) {
	t.Helper()
	c := model.NewAPIv4Client(server)
	password := rand.Text() + "aA1!"
	_, _, err := c.CreateUser(t.Context(), &model.User{Username: name, Email: name + "@example.org", Password: password})
	check(t, err)
	u, _, err := c.Login(t.Context(), name, password)
	check(t, err)
	return c, u, password
}

// Capture only the fake device's requests to the stock proxy.
func proxy(t *testing.T, device string) func(string) int {
	t.Helper()
	var mu sync.Mutex
	counts := make(map[string]int)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/send_push", func(w http.ResponseWriter, r *http.Request) {
		var msg model.PushNotification
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if msg.Type == model.PushTypeMessage && msg.DeviceId == device {
			mu.Lock()
			counts[msg.PostId]++
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"status":"OK"}`))
	})
	l, err := net.Listen("tcp", "receiver:8080")
	check(t, err)
	s := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second}
	t.Cleanup(func() { check(t, s.Close()) })
	go func() {
		if err := s.Serve(l); err != http.ErrServerClosed {
			t.Error(err)
		}
	}()
	return func(post string) int {
		mu.Lock()
		defer mu.Unlock()
		return counts[post]
	}
}

func TestPush(t *testing.T) {
	if os.Getenv("PUSH_FIXTURE") != "1" {
		t.Skip("run make integration")
	}
	ctx := t.Context()
	device := rand.Text()
	official := proxy(t, device)
	sender, author, _ := login(t, "author")
	bundle, err := os.Open("/probe/plugin.tar.gz")
	check(t, err)
	defer func() { check(t, bundle.Close()) }()
	manifest, _, err := sender.UploadPlugin(ctx, bundle)
	check(t, err)
	_, err = sender.EnablePlugin(ctx, manifest.Id)
	check(t, err)
	recipient, user, password := login(t, "recipient")
	team, _, err := sender.CreateTeam(ctx, &model.Team{Name: "testteam", DisplayName: "Test", Type: model.TeamOpen})
	check(t, err)
	_, _, err = sender.AddTeamMember(ctx, team.Id, user.Id)
	check(t, err)
	channel, _, err := sender.GetChannelByName(ctx, "town-square", team.Id, "")
	check(t, err)
	dm, _, err := sender.CreateDirectChannel(ctx, author.Id, user.Id)
	check(t, err)

	setPush := func(level string) {
		t.Helper()
		user.NotifyProps["push"] = level
		user.NotifyProps["push_status"] = "online"
		user.NotifyProps["push_threads"] = "all"
		_, _, err := recipient.PatchUser(ctx, user.Id, &model.UserPatch{NotifyProps: user.NotifyProps})
		check(t, err)
	}
	setPush("mention")
	sessions, _, err := recipient.GetSessions(ctx, user.Id, "")
	check(t, err)
	if len(sessions) != 1 || sessions[0].DeviceId != "" {
		t.Fatal("expected a single session without a device")
	}

	observed := func(post string) int {
		t.Helper()
		r, err := recipient.DoAPIRequest(ctx, http.MethodGet, server+"/plugins/"+manifest.Id+"/?post="+post, "", "")
		check(t, err)
		defer func() { check(t, r.Body.Close()) }()
		var count int
		_, err = fmt.Fscan(r.Body, &count)
		check(t, err)
		return count
	}
	type expectation struct {
		name, id    string
		hook, stock int
	}
	var expected []expectation
	post := func(name, channel, root, message string, hook, stock int) string {
		t.Helper()
		p, _, err := sender.CreatePost(ctx, &model.Post{ChannelId: channel, RootId: root, Message: message})
		check(t, err)
		expected = append(expected, expectation{name, p.Id, hook, stock})
		deadline := time.Now().Add(10 * time.Second)
		for {
			a, b := observed(p.Id), official(p.Id)
			if a == hook && b == stock {
				break
			}
			if time.Now().After(deadline) || a > hook || b > stock {
				t.Fatalf("%s: hook=%d proxy=%d, want %d/%d", name, a, b, hook, stock)
			}
			time.Sleep(100 * time.Millisecond)
		}
		return p.Id
	}

	post("ordinary channel post", channel.Id, "", "hello", 0, 0)
	root := post("mention without device", channel.Id, "", "@recipient hello", 1, 0)
	post("direct message", dm.Id, "", "direct", 1, 0)
	post("thread reply", channel.Id, root, "@recipient reply", 1, 0)
	_, err = recipient.UpdateThreadFollowForUser(ctx, user.Id, team.Id, root, true)
	check(t, err)
	post("followed thread before saving channel settings", channel.Id, root, "reply without mention", 0, 0)
	mobile := model.NewAPIv4Client(server)
	_, _, err = mobile.Login(ctx, user.Username, password)
	check(t, err)
	_, err = mobile.AttachDeviceProps(ctx, map[string]string{"device_id": "android_rn-v2:" + device})
	check(t, err)
	// A fresh Town Square membership differs from explicitly saving "default"
	// on these server images. Compare the hook with the stock route in both states.
	post("initial thread with device", channel.Id, root, "next reply", 0, 0)
	_, err = recipient.UpdateChannelNotifyProps(ctx, channel.Id, user.Id, map[string]string{"push": "default"})
	check(t, err)
	post("followed thread with inherited settings", channel.Id, root, "new reply", 1, 1)
	post("parallel delivery", channel.Id, "", "@recipient both", 1, 1)
	_, err = recipient.UpdateChannelNotifyProps(ctx, channel.Id, user.Id, map[string]string{"push": "none"})
	check(t, err)
	post("channel disabled", channel.Id, "", "@recipient muted", 0, 0)
	_, err = recipient.UpdateChannelNotifyProps(ctx, channel.Id, user.Id, map[string]string{"push": "default"})
	check(t, err)
	_, _, err = recipient.UpdateUserStatus(ctx, user.Id, &model.Status{UserId: user.Id, Status: model.StatusDnd})
	check(t, err)
	post("do not disturb", channel.Id, "", "@recipient quiet", 0, 0)
	_, _, err = recipient.UpdateUserStatus(ctx, user.Id, &model.Status{UserId: user.Id, Status: model.StatusOnline})
	check(t, err)
	setPush("none")
	post("disabled", channel.Id, "", "@recipient silent", 0, 0)
	setPush("mention")
	post("restored", channel.Id, "", "@recipient again", 1, 1)
	_, err = mobile.Logout(ctx)
	check(t, err)
	post("followed thread after device logout", channel.Id, root, "after logout", 1, 0)

	// Recheck negative cases and duplicates after the final positive control.
	time.Sleep(time.Second)
	for _, want := range expected {
		a, b := observed(want.id), official(want.id)
		t.Logf("%s: hook=%d proxy=%d", want.name, a, b)
		if a != want.hook || b != want.stock {
			t.Errorf("want %d/%d", want.hook, want.stock)
		}
	}
}
