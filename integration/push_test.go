package integration

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

// Both HTTP targets run in the disposable Mattermost network namespace.
func proxy(t *testing.T, device string, relay *receiver) func(string) int {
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
		if msg.Type == model.PushTypeMessage && msg.DeviceId != device {
			t.Error("a non-official device reached the stock proxy")
		}
		if msg.Type == model.PushTypeMessage && msg.DeviceId == device {
			mu.Lock()
			counts[msg.PostId]++
			mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"status":"OK"}`))
	})
	mux.HandleFunc("POST /v1/android", relay.handle)
	l, err := net.Listen("tcp", "127.0.0.1:8080")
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
	relay := &receiver{secret: rand.Text() + rand.Text(), requests: map[string][]string{}, bindings: map[string]binding{}, titles: map[string]string{}, t: t}
	official := proxy(t, device, relay)
	sender, author, _ := login(t, "author")
	bundle, err := os.Open("/probe/plugin.tar.gz")
	check(t, err)
	defer func() { check(t, bundle.Close()) }()
	manifest, _, err := sender.UploadPlugin(ctx, bundle)
	check(t, err)
	settings := map[string]string{"ServiceURL": "http://127.0.0.1:8080", "Secret": relay.secret}
	cfg, err := sender.DoAPIPutJSON(ctx, "/config/patch", map[string]any{
		"PluginSettings": map[string]any{"Plugins": map[string]any{manifest.Id: settings}},
	})
	check(t, err)
	check(t, cfg.Body.Close())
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
	author.NotifyProps["push"] = "mention"
	author.NotifyProps["push_status"] = "online"
	_, _, err = sender.PatchUser(ctx, author.Id, &model.UserPatch{NotifyProps: author.NotifyProps})
	check(t, err)
	setPush("mention")
	sessions, _, err := recipient.GetSessions(ctx, user.Id, "")
	check(t, err)
	if len(sessions) != 1 || sessions[0].DeviceId != "" {
		t.Fatal("expected a single session without a device")
	}

	endpoint := server + "/plugins/" + manifest.Id + "/v1/device"
	revision := func(c *model.Client4) string {
		t.Helper()
		resp, err := c.DoAPIRequest(ctx, http.MethodGet, endpoint, "", "")
		check(t, err)
		check(t, resp.Body.Close())
		tag := resp.Header.Get("ETag")
		if resp.StatusCode != http.StatusNoContent || len(tag) != 66 {
			t.Fatal("missing registry validator")
		}
		return tag
	}
	register := func(c *model.Client4, token string) string {
		t.Helper()
		data := `{"platform":"android","token":"` + token + `"}`
		method := http.MethodPut
		if token == "" {
			method = http.MethodDelete
			data = ""
		}
		resp, err := c.DoAPIRequestReader(ctx, method, endpoint, "application/json", strings.NewReader(data), map[string]string{"If-Match": revision(c)})
		check(t, err)
		check(t, resp.Body.Close())
		if resp.StatusCode != 204 {
			t.Fatalf("device status %d", resp.StatusCode)
		}
		id := resp.Header.Get("Ummka-Push-Registration")
		if token == "" {
			if id != "" {
				t.Fatal("DELETE returned a registration")
			}
			return ""
		}
		if _, err := hex.DecodeString(id); err != nil || len(id) != 64 {
			t.Fatal("missing or invalid registration")
		}
		owner := user.Id
		if c == sender {
			owner = author.Id
		}
		relay.mu.Lock()
		relay.bindings[token] = binding{owner, id}
		relay.mu.Unlock()
		return id
	}
	unauth := model.NewAPIv4Client(server)
	resp, _ := unauth.DoAPIRequestReader(ctx, http.MethodPut, endpoint, "application/json", strings.NewReader(`{"platform":"android","token":"fake"}`), map[string]string{"Mattermost-User-Id": user.Id})
	if resp == nil || resp.StatusCode != 401 {
		t.Fatal("untrusted request not rejected with 401")
	}
	check(t, resp.Body.Close())
	old := revision(recipient)
	register(recipient, "")
	stale, _ := recipient.DoAPIRequestReader(ctx, http.MethodPut, endpoint, "application/json", strings.NewReader(`{"platform":"android","token":"late"}`), map[string]string{"If-Match": old})
	if stale == nil || stale.StatusCode != http.StatusPreconditionFailed {
		t.Fatal("late PUT after removal was not refused")
	}
	check(t, stale.Body.Close())
	phone := register(recipient, "phone")
	if register(recipient, "phone") != phone {
		t.Fatal("repeat changed the registration")
	}
	authorPhone := register(sender, "author-phone")
	observed := func(post string) int { return len(relay.tokens(user.Id, post)) }
	type expectation struct {
		name, id     string
		ummka, stock int
	}
	var expected []expectation
	post := func(name, channel, root, message string, ummka, stock int) string {
		t.Helper()
		p, _, err := sender.CreatePost(ctx, &model.Post{ChannelId: channel, RootId: root, Message: message})
		check(t, err)
		expected = append(expected, expectation{name, p.Id, ummka, stock})
		deadline := time.Now().Add(10 * time.Second)
		for {
			a, b := observed(p.Id), official(p.Id)
			if a == ummka && b == stock {
				break
			}
			if time.Now().After(deadline) || a > ummka || b > stock {
				t.Fatalf("%s: ummka=%d proxy=%d, want %d/%d", name, a, b, ummka, stock)
			}
			time.Sleep(100 * time.Millisecond)
		}
		return p.Id
	}

	post("ordinary channel post", channel.Id, "", "hello", 0, 0)
	root := post("mention without official device", channel.Id, "", "@recipient hello", 1, 0)
	direct := post("direct message", dm.Id, "", "direct", 1, 0)
	if relay.title(user.Id, direct) != "@author" {
		t.Fatal("unexpected DM sender")
	}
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
	both := post("parallel delivery", channel.Id, "", "@recipient both", 1, 1)
	if !slices.Equal(relay.tokens(user.Id, both), []string{"phone"}) {
		t.Fatal("wrong recipient")
	}
	hook, _, err := sender.CreateIncomingWebhook(ctx, &model.IncomingWebhook{ChannelId: channel.Id, DisplayName: "Builds"})
	check(t, err)
	payload := `{"channel":"@recipient","username":"Builds","text":"build finished","icon_url":"https://example.invalid/icon.png"}`
	hookResponse, err := unauth.DoAPIRequestReader(ctx, http.MethodPost, server+"/hooks/"+hook.Id, "application/json", strings.NewReader(payload), nil)
	if err != nil {
		t.Fatal("could not post a webhook DM")
	}
	check(t, hookResponse.Body.Close())
	posts, _, err := sender.GetPostsForChannel(ctx, dm.Id, 0, 1, "", false, false)
	check(t, err)
	if len(posts.Order) == 0 || posts.Posts[posts.Order[0]].GetProp(model.PostPropsFromWebhook) != "true" {
		t.Fatal("missing webhook DM")
	}
	webhookID := posts.Order[0]
	expected = append(expected, expectation{"webhook DM", webhookID, 1, 1})
	until := time.Now().Add(10 * time.Second)
	// Mattermost includes both DM participants for webhook posts.
	for (observed(webhookID) == 0 || len(relay.tokens(author.Id, webhookID)) == 0) && time.Now().Before(until) {
		time.Sleep(50 * time.Millisecond)
	}
	if !slices.Equal(relay.tokens(author.Id, webhookID), []string{"author-phone"}) ||
		!slices.Equal(relay.tokens(user.Id, webhookID), []string{"phone"}) {
		t.Fatal("expected one webhook push per participant")
	}
	if relay.title(user.Id, webhookID) != "Builds" || relay.title(author.Id, webhookID) != "Builds" {
		t.Fatal("webhook DM did not use the integration name")
	}
	// Make the service wait until the official delivery has already arrived.
	blocked := make(chan struct{})
	release := sync.OnceFunc(func() { close(blocked) })
	defer release()
	relay.reply("phone", func() int {
		select {
		case <-blocked:
		case <-time.After(12 * time.Second):
			t.Error("official delivery waited for the relay")
		}
		return 410
	})
	post("blocked service", channel.Id, "", "@recipient stalled", 1, 1)
	register(recipient, "replacement")
	relay.reply("", nil)
	release()
	var attempts atomic.Int32
	relay.reply("replacement", func() int {
		if attempts.Add(1) == 1 {
			return 503
		}
		return 204
	})
	retried := post("retry keeps event identity", channel.Id, "", "@recipient retry", 2, 1)
	relay.reply("", nil)
	if !slices.Equal(relay.tokens(user.Id, retried), []string{"replacement", "replacement"}) {
		t.Fatal("retry used unexpected registration")
	}
	// A second Ummka login and the official session must all remain independent.
	second := model.NewAPIv4Client(server)
	_, _, err = second.Login(ctx, user.Username, password)
	check(t, err)
	register(second, "tablet")
	multi := post("two Ummka sessions", channel.Id, "", "@recipient multiple", 2, 1)
	got := relay.tokens(user.Id, multi)
	slices.Sort(got)
	if !slices.Equal(got, []string{"replacement", "tablet"}) {
		t.Fatal("wrong session set")
	}
	register(second, "")
	register(second, "")
	post("unregistered tablet", channel.Id, "", "@recipient unregistered", 1, 1)
	register(second, "tablet")
	active, _, err := recipient.GetSessions(ctx, user.Id, "")
	check(t, err)
	if len(active) != 3 {
		t.Fatal("expected three sessions")
	}
	var tablet string
	for _, s := range active {
		if s.Id != sessions[0].Id && s.DeviceId == "" {
			tablet = s.Id
		}
	}
	if tablet == "" {
		t.Fatal("no tablet session")
	}
	_, err = recipient.RevokeSession(ctx, user.Id, tablet)
	check(t, err)
	post("revoked tablet", channel.Id, "", "@recipient revoked", 1, 1)
	relay.reply("replacement", func() int { return 410 })
	post("permanent device failure", channel.Id, "", "@recipient retired", 1, 1)
	relay.reply("", nil)
	// TestGoneRetiresDevice checks retirement after the worker finishes.
	// An observed HTTP request alone does not mean the KV update is done.
	register(recipient, "restored")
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

	// Both accounts have live registrations. Only the DM recipient should get a push.
	// Mattermost suppresses online pushes while the target DM is active.
	_, _, err = sender.ViewChannel(ctx, author.Id, &model.ChannelView{ChannelId: channel.Id, PrevChannelId: dm.Id})
	check(t, err)
	reverse, _, err := recipient.CreatePost(ctx, &model.Post{ChannelId: dm.Id, Message: "to the author"})
	check(t, err)
	expected = append(expected, expectation{"no push to the DM sender", reverse.Id, 0, 0})
	deadline := time.Now().Add(10 * time.Second)
	for len(relay.tokens(author.Id, reverse.Id)) == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if len(relay.tokens(author.Id, reverse.Id)) == 0 {
		t.Fatal("second account did not receive the DM")
	}
	// Keep both sessions live while checking for delayed sender deliveries.
	quietUntil := time.Now().Add(time.Second)
	for time.Now().Before(quietUntil) {
		if observed(reverse.Id) != 0 || !slices.Equal(relay.tokens(author.Id, reverse.Id), []string{"author-phone"}) {
			t.Fatal("second account was not isolated")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// The same installation changes accounts while the old login is valid.
	if id := register(recipient, "author-phone"); id == authorPhone || id == phone {
		t.Fatal("handoff reused an old registration")
	}
	previous, _, err := recipient.CreatePost(ctx, &model.Post{ChannelId: dm.Id, Message: "previous account"})
	check(t, err)
	moved := post("account handoff", dm.Id, "", "new account", 1, 0)
	if !slices.Equal(relay.tokens(user.Id, moved), []string{"author-phone"}) {
		t.Fatal("new account did not receive the transferred device")
	}
	_, err = recipient.Logout(ctx)
	check(t, err)
	post("Ummka logout", channel.Id, "", "@recipient signed out", 0, 0)
	// Recheck all deliveries after pending workers have had time to run.
	time.Sleep(time.Second)
	if len(relay.tokens(author.Id, previous.Id)) != 0 {
		t.Fatal("previous account still reached the transferred device")
	}
	for _, want := range expected {
		a, b := observed(want.id), official(want.id)
		t.Logf("%s: ummka=%d proxy=%d", want.name, a, b)
		if a != want.ummka || b != want.stock {
			t.Errorf("want %d/%d", want.ummka, want.stock)
		}
	}
}

type binding struct{ user, id string }

type receiver struct {
	bindings map[string]binding
	t        *testing.T
	secret   string
	mu       sync.Mutex
	requests map[string][]string
	titles   map[string]string
	respond  func(string) int
}

func (s *receiver) handle(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token          string                        `json:"token"`
		ID             string                        `json:"event_id"`
		RegistrationID string                        `json:"registration_id"`
		PostID         string                        `json:"post_id"`
		Preview        *struct{ Title, Body string } `json:"preview"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if r.Header.Get("Authorization") != "Bearer "+s.secret || dec.Decode(&req) != nil || req.Token == "" || len(req.ID) != 64 {
		s.t.Error("invalid delivery request")
		w.WriteHeader(400)
		return
	}
	s.mu.Lock()
	b, ok := s.bindings[req.Token]
	if !ok || b.id != req.RegistrationID || eventID(b.user, req.PostID) != req.ID {
		s.t.Error("delivery does not match the registered installation and post")
	}
	s.requests[req.ID] = append(s.requests[req.ID], req.Token)
	if req.Preview != nil {
		s.titles[req.ID] = req.Preview.Title
	}
	respond := s.respond
	s.mu.Unlock()
	status := 204
	if respond != nil {
		status = respond(req.Token)
	}
	if status == 503 {
		w.Header().Set("Retry-After", "1")
	}
	w.WriteHeader(status)
}

func eventID(user, post string) string {
	sum := sha256.Sum256([]byte(user + ":" + post))
	return hex.EncodeToString(sum[:])
}

func (s *receiver) title(user, post string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.titles[eventID(user, post)]
}

func (s *receiver) tokens(user, post string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests[eventID(user, post)]...)
}

func (s *receiver) reply(device string, f func() int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.respond = func(token string) int {
		if f != nil && token == device {
			return f()
		}
		return 204
	}
}
