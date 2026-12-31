package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func setupTestEnv(t *testing.T) (*gorm.DB, *gin.Engine) {
	t.Helper()
	stopWorker()

	dsn := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	d, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		NamingStrategy: schema.NamingStrategy{TablePrefix: "x_"},
	})
	if err != nil {
		t.Fatalf("open named memory sqlite: %v", err)
	}
	origConf := conf.Conf
	conf.Conf = &conf.Config{Database: conf.Database{Type: "sqlite3", TablePrefix: "x_"}}
	db.Init(d)
	if err := Migrate(); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}

	origNow := nowFunc
	origClient := httpClientOverride
	origTG := telegramAPIBase
	origLookup := lookupIPAddrFunc
	origRetry := retryDelays
	origPoll := workerPollInterval
	origRet := retentionInterval

	t.Cleanup(func() {
		stopWorker()
		conf.Conf = origConf
		nowFunc = origNow
		httpClientOverride = origClient
		telegramAPIBase = origTG
		lookupIPAddrFunc = origLookup
		retryDelays = origRetry
		workerPollInterval = origPoll
		retentionInterval = origRet
		sqlDB, err := d.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r.Group("/api/admin/notification"))
	return d, r
}

func doJSON(t *testing.T, r *gin.Engine, method, path string, body interface{}) (int, apiResp) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var resp apiResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("%s %s invalid json %q: %v", method, path, w.Body.String(), err)
	}
	return w.Code, resp
}

func decodeData[T any](t *testing.T, resp apiResp) T {
	t.Helper()
	raw, err := json.Marshal(resp.Data)
	if err != nil {
		t.Fatalf("marshal data: %v", err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal data %s: %v", string(raw), err)
	}
	return out
}

func TestDefaultRulesAndEvents(t *testing.T) {
	_, r := setupTestEnv(t)

	httpCode, resp := doJSON(t, r, http.MethodGet, "/api/admin/notification/rule/list", nil)
	if httpCode != 200 || resp.Code != 200 {
		t.Fatalf("unexpected resp: http=%d api=%+v", httpCode, resp)
	}
	rules := decodeData[[]RuleDTO](t, resp)
	wantEvents := []string{"success", "failed", "expiring", "expired", "auth", "ffmpeg", "no_video", "recovered"}
	if len(rules) != len(wantEvents) {
		t.Fatalf("got %d rules, want %d", len(rules), len(wantEvents))
	}
	for i, want := range wantEvents {
		got := rules[i]
		if got.Event != want {
			t.Errorf("rule[%d].event = %q, want %q", i, got.Event, want)
		}
		wantOn := want != "success"
		if got.Inbox != wantOn || got.Push != wantOn {
			t.Errorf("rule %q inbox=%v push=%v, want %v", want, got.Inbox, got.Push, wantOn)
		}
		if got.ChannelIDs == nil || len(got.ChannelIDs) != 0 {
			t.Errorf("rule %q channel_ids=%#v, want empty slice", want, got.ChannelIDs)
		}
		if got.IntervalHours != 24 {
			t.Errorf("rule %q interval_hours=%d, want 24", want, got.IntervalHours)
		}
	}

	// Default success event is off: Emit creates no inbox row and no delivery.
	if err := Emit(Event{Source: "emby", Event: EventSuccess, Level: LevelSuccess, Title: "ok", StorageID: 1}); err != nil {
		t.Fatalf("Emit success: %v", err)
	}
	_, listResp := doJSON(t, r, http.MethodGet, "/api/admin/notification/list?unread=false", nil)
	list := decodeData[listNotificationResult](t, listResp)
	if list.Total != 0 || list.Unread != 0 || list.Content == nil {
		t.Fatalf("expected empty list, got %+v", list)
	}

	// Unknown event rejected.
	if err := Emit(Event{Event: "bogus"}); err == nil {
		t.Fatal("expected error for unknown event")
	}
}

func TestCoalescingSeverityUpgradeAndReopen(t *testing.T) {
	d, r := setupTestEnv(t)

	// Add an enabled mock webhook channel so deliveries are tracked.
	if err := d.Create(&NotificationChannel{
		Name:    "wh",
		Type:    ChannelWebhook,
		Enabled: true,
		URL:     "https://hooks.example.com/notify",
	}).Error; err != nil {
		t.Fatalf("create channel: %v", err)
	}

	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return base }

	// 1) Initial warning event -> new notification + 1 delivery.
	if err := Emit(Event{Source: "emby", Event: EventFailed, Level: LevelWarning, Title: "fail 1", Message: "first", StorageID: 7}); err != nil {
		t.Fatal(err)
	}
	// 2) Same event/storage/level 1h later -> coalesced (count=2, no new delivery).
	nowFunc = func() time.Time { return base.Add(time.Hour) }
	if err := Emit(Event{Source: "emby", Event: EventFailed, Level: LevelWarning, Title: "fail 2", Message: "second", StorageID: 7}); err != nil {
		t.Fatal(err)
	}

	var notifs []Notification
	var deliveries []NotificationDelivery
	d.Find(&notifs)
	d.Find(&deliveries)
	if len(notifs) != 1 || notifs[0].Count != 2 || notifs[0].Title != "fail 2" {
		t.Fatalf("expected coalesced single notif count=2, got %+v", notifs)
	}
	if len(deliveries) != 1 {
		t.Fatalf("expected 1 delivery after coalesce, got %d", len(deliveries))
	}

	// 3) Severity upgrade (warning -> error) within 24h -> new notification + delivery.
	nowFunc = func() time.Time { return base.Add(2 * time.Hour) }
	if err := Emit(Event{Source: "emby", Event: EventFailed, Level: LevelError, Title: "fail escalated", StorageID: 7}); err != nil {
		t.Fatal(err)
	}
	d.Order("id ASC").Find(&notifs)
	d.Find(&deliveries)
	if len(notifs) != 2 || notifs[1].Level != LevelError || notifs[1].Count != 1 {
		t.Fatalf("expected new escalated notif, got %+v", notifs)
	}
	if len(deliveries) != 2 {
		t.Fatalf("expected 2 deliveries after upgrade, got %d", len(deliveries))
	}

	// 4) Recovered event arrives, then failed arrives within 24h -> reopens as new notif + delivery.
	nowFunc = func() time.Time { return base.Add(3 * time.Hour) }
	if err := Emit(Event{Source: "emby", Event: EventRecovered, Level: LevelSuccess, Title: "recovered", StorageID: 7}); err != nil {
		t.Fatal(err)
	}
	nowFunc = func() time.Time { return base.Add(4 * time.Hour) }
	if err := Emit(Event{Source: "emby", Event: EventFailed, Level: LevelError, Title: "fail reopened", StorageID: 7}); err != nil {
		t.Fatal(err)
	}
	d.Order("id ASC").Find(&notifs)
	d.Find(&deliveries)
	if len(notifs) != 4 || notifs[3].Title != "fail reopened" || notifs[3].Count != 1 {
		t.Fatalf("expected reopened notif, got %+v", notifs)
	}
	if len(deliveries) != 4 {
		t.Fatalf("expected 4 deliveries after recover+reopen, got %d", len(deliveries))
	}

	// 5) Outside 24h window -> new notification + delivery.
	nowFunc = func() time.Time { return base.Add(29 * time.Hour) }
	if err := Emit(Event{Source: "emby", Event: EventFailed, Level: LevelError, Title: "fail next day", StorageID: 7}); err != nil {
		t.Fatal(err)
	}
	d.Order("id ASC").Find(&notifs)
	if len(notifs) != 5 {
		t.Fatalf("expected new notif outside 24h window, got %d", len(notifs))
	}

	// Verify API filters & unread/read/delete.
	_, listResp := doJSON(t, r, http.MethodGet, "/api/admin/notification/list?level=error&unread=true&source=emby", nil)
	res := decodeData[listNotificationResult](t, listResp)
	if res.Total != 3 || res.Unread != 5 {
		t.Fatalf("filtered list got total=%d unread=%d, want 3/5", res.Total, res.Unread)
	}

	_, unreadResp := doJSON(t, r, http.MethodGet, "/api/admin/notification/unread", nil)
	u := decodeData[map[string]int64](t, unreadResp)
	if u["unread"] != 5 {
		t.Fatalf("unread endpoint got %d, want 5", u["unread"])
	}

	// Mark single read.
	doJSON(t, r, http.MethodPost, "/api/admin/notification/read", map[string]uint{"id": notifs[0].ID})
	_, unreadResp = doJSON(t, r, http.MethodGet, "/api/admin/notification/unread", nil)
	u = decodeData[map[string]int64](t, unreadResp)
	if u["unread"] != 4 {
		t.Fatalf("after single read got %d, want 4", u["unread"])
	}

	// Mark all read (id=0).
	doJSON(t, r, http.MethodPost, "/api/admin/notification/read", map[string]uint{"id": 0})
	_, unreadResp = doJSON(t, r, http.MethodGet, "/api/admin/notification/unread", nil)
	u = decodeData[map[string]int64](t, unreadResp)
	if u["unread"] != 0 {
		t.Fatalf("after mark all read got %d, want 0", u["unread"])
	}

	// Delete notification also removes its deliveries.
	_, delResp := doJSON(t, r, http.MethodPost, "/api/admin/notification/delete", map[string]uint{"id": notifs[0].ID})
	if delResp.Code != 200 {
		t.Fatalf("delete failed: %+v", delResp)
	}
	var remDeliveries int64
	d.Model(&NotificationDelivery{}).Where("notification_id = ?", notifs[0].ID).Count(&remDeliveries)
	if remDeliveries != 0 {
		t.Fatalf("expected deliveries deleted with notif, got %d", remDeliveries)
	}
}

func TestChannelRedactionAndPreserveSecrets(t *testing.T) {
	d, r := setupTestEnv(t)

	// Create telegram channel.
	_, saveResp := doJSON(t, r, http.MethodPost, "/api/admin/notification/channel/save", ChannelDTO{
		Name:     "tg-main",
		Type:     ChannelTelegram,
		Enabled:  true,
		BotToken: "123456:SECRET_TOKEN",
		ChatID:   "-100123",
		TopicID:  "42",
	})
	if saveResp.Code != 200 {
		t.Fatalf("save tg failed: %+v", saveResp)
	}
	saved := decodeData[ChannelDTO](t, saveResp)
	if saved.BotToken != "" || saved.Headers != "" || saved.URL != "" {
		t.Fatalf("secrets leaked in save response: %+v", saved)
	}

	// Update with blank bot_token -> preserves prior secret.
	_, updResp := doJSON(t, r, http.MethodPost, "/api/admin/notification/channel/save", ChannelDTO{
		ID:       saved.ID,
		Name:     "tg-renamed",
		Type:     ChannelTelegram,
		Enabled:  false,
		BotToken: "",
		ChatID:   "-100456",
		TopicID:  "42",
	})
	if updResp.Code != 200 {
		t.Fatalf("update tg failed: %+v", updResp)
	}
	var stored NotificationChannel
	d.First(&stored, saved.ID)
	if stored.BotToken != "123456:SECRET_TOKEN" || stored.Name != "tg-renamed" || stored.ChatID != "-100456" {
		t.Fatalf("unexpected stored tg channel: %+v", stored)
	}

	// Create webhook channel.
	_, whResp := doJSON(t, r, http.MethodPost, "/api/admin/notification/channel/save", ChannelDTO{
		Name:     "wh-main",
		Type:     ChannelWebhook,
		Enabled:  true,
		URL:      "https://hooks.example.com/hook?key=supersecret",
		Headers:  `{"Authorization":"Bearer mytoken123"}`,
		Template: `{"msg":"[{{level}}] {{title}} - {{message}}","src":"{{source}}","ev":"{{event}}","sid":"{{storage_id}}"}`,
	})
	if whResp.Code != 200 {
		t.Fatalf("save wh failed: %+v", whResp)
	}
	whSaved := decodeData[ChannelDTO](t, whResp)

	// Update webhook with blank url and headers -> preserves both.
	_, whUpd := doJSON(t, r, http.MethodPost, "/api/admin/notification/channel/save", ChannelDTO{
		ID:       whSaved.ID,
		Name:     "wh-renamed",
		Type:     ChannelWebhook,
		Enabled:  true,
		URL:      "",
		Headers:  "",
		Template: `{"text":"{{title}}"}`,
	})
	if whUpd.Code != 200 {
		t.Fatalf("update wh failed: %+v", whUpd)
	}
	var storedWH NotificationChannel
	d.First(&storedWH, whSaved.ID)
	if storedWH.URL != "https://hooks.example.com/hook?key=supersecret" || storedWH.Headers != `{"Authorization":"Bearer mytoken123"}` {
		t.Fatalf("webhook secrets not preserved: %+v", storedWH)
	}

	// List redacts bot_token, headers, url.
	_, listResp := doJSON(t, r, http.MethodGet, "/api/admin/notification/channel/list", nil)
	list := decodeData[[]ChannelDTO](t, listResp)
	if len(list) != 2 {
		t.Fatalf("expected 2 channels, got %d", len(list))
	}
	for _, ch := range list {
		if ch.BotToken != "" || ch.Headers != "" || ch.URL != "" {
			t.Fatalf("channel list leaked secrets: %+v", ch)
		}
	}

	// Reject unsafe webhook URLs and invalid headers/templates.
	badCases := []ChannelDTO{
		{Name: "bad1", Type: ChannelWebhook, URL: "http://127.0.0.1:8080/hook"},
		{Name: "bad2", Type: ChannelWebhook, URL: "http://localhost/hook"},
		{Name: "bad3", Type: ChannelWebhook, URL: "http://10.0.0.5/hook"},
		{Name: "bad4", Type: ChannelWebhook, URL: "http://169.254.169.254/latest/meta-data"},
		{Name: "bad5", Type: ChannelWebhook, URL: "ftp://hooks.example.com/hook"},
		{Name: "bad6", Type: ChannelWebhook, URL: "https://user:pass@hooks.example.com/hook"},
		{Name: "bad7", Type: ChannelWebhook, URL: "https://hooks.example.com/hook", Headers: `{"X-Test":"a\r\nb"}`},
		{Name: "bad8", Type: ChannelWebhook, URL: "https://hooks.example.com/hook", Headers: `["not-object"]`},
		{Name: "bad9", Type: ChannelWebhook, URL: "https://hooks.example.com/hook", Template: `{"broken":`},
	}
	for _, bc := range badCases {
		_, br := doJSON(t, r, http.MethodPost, "/api/admin/notification/channel/save", bc)
		if br.Code == 200 {
			t.Errorf("expected rejection for %+v", bc)
		}
	}
}

func TestSSRFAndRedirectBlocking(t *testing.T) {
	// Start local mock server on 127.0.0.1.
	var hit atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Add(1)
		w.WriteHeader(200)
	}))
	defer srv.Close()

	// Default safe client MUST block loopback server.
	ch := &NotificationChannel{
		Name: "local",
		Type: ChannelWebhook,
		URL:  srv.URL,
	}
	err := sendWebhook(context.Background(), ch, &Notification{Source: "emby", Event: "failed", Level: "error", Title: "t"})
	if err == nil || hit.Load() != 0 {
		t.Fatalf("expected loopback blocked, err=%v hit=%d", err, hit.Load())
	}

	// Test DNS-based SSRF block via lookupIPAddrFunc.
	origLookup := lookupIPAddrFunc
	defer func() { lookupIPAddrFunc = origLookup }()
	lookupIPAddrFunc = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("192.168.1.50")}}, nil
	}
	chDNS := &NotificationChannel{
		Name: "rebind",
		Type: ChannelWebhook,
		URL:  "https://rebind.example.com/hook",
	}
	if err := sendWebhook(context.Background(), chDNS, &Notification{Source: "emby", Event: "failed", Level: "error", Title: "t"}); err == nil {
		t.Fatal("expected DNS resolution to private IP to be blocked")
	}

	// Verify unsafe IP classification directly.
	unsafe := []string{
		"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1", "169.254.169.254",
		"100.64.0.1", "0.0.0.0", "::1", "::ffff:127.0.0.1", "::ffff:10.1.2.3",
		"fc00::1", "fe80::1", "64:ff9b::127.0.0.1", "224.0.0.1",
	}
	for _, s := range unsafe {
		if !isUnsafeIP(net.ParseIP(s)) {
			t.Errorf("expected %s to be unsafe", s)
		}
	}
	safe := []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"}
	for _, s := range safe {
		if isUnsafeIP(net.ParseIP(s)) {
			t.Errorf("expected %s to be safe", s)
		}
	}

	// Verify redirect blocking on defaultSafeClient (CheckRedirect refuses redirects).
	if err := defaultSafeClient.CheckRedirect(&http.Request{}, nil); err == nil {
		t.Fatal("expected CheckRedirect to block redirects")
	}
}

func TestTelegramAndWebhookMocksAndErrorRedaction(t *testing.T) {
	d, r := setupTestEnv(t)

	var (
		mu       sync.Mutex
		tgPath   string
		tgBody   map[string]interface{}
		whHeader string
		whBody   []byte
		tgStatus = 200
		whStatus = 200
		tgResp   = `{"ok":true}`
	)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasPrefix(req.URL.Path, "/bot") {
			tgPath = req.URL.Path
			_ = json.NewDecoder(req.Body).Decode(&tgBody)
			w.WriteHeader(tgStatus)
			_, _ = w.Write([]byte(tgResp))
			return
		}
		if req.URL.Path == "/redirect" {
			http.Redirect(w, req, "/target", http.StatusFound)
			return
		}
		whHeader = req.Header.Get("X-Secret-Auth")
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(req.Body)
		whBody = buf.Bytes()
		w.WriteHeader(whStatus)
	}))
	defer mock.Close()

	// Use mock client that inherits redirect-blocking CheckRedirect from defaultSafeClient.
	httpClientOverride = &http.Client{
		Transport:     mock.Client().Transport,
		Timeout:       5 * time.Second,
		CheckRedirect: defaultSafeClient.CheckRedirect,
	}
	telegramAPIBase = mock.URL

	// 1) Telegram success with topic_id.
	tgCh := NotificationChannel{
		Name:     "tg",
		Type:     ChannelTelegram,
		Enabled:  true,
		BotToken: "999:SUPER_SECRET_BOT_TOKEN",
		ChatID:   "-100999",
		TopicID:  "7",
	}
	d.Create(&tgCh)
	_, resp := doJSON(t, r, http.MethodPost, "/api/admin/notification/channel/test", map[string]uint{"id": tgCh.ID})
	if resp.Code != 200 {
		t.Fatalf("telegram test failed: %+v", resp)
	}
	mu.Lock()
	if tgPath != "/bot999:SUPER_SECRET_BOT_TOKEN/sendMessage" {
		t.Fatalf("unexpected tg path: %s", tgPath)
	}
	if int64(tgBody["message_thread_id"].(float64)) != 7 {
		t.Fatalf("unexpected thread id: %#v", tgBody)
	}
	mu.Unlock()

	// 2) Telegram error redacts token.
	mu.Lock()
	tgStatus = 401
	tgResp = `{"ok":false,"error_code":401,"description":"Unauthorized"}`
	mu.Unlock()
	_, resp = doJSON(t, r, http.MethodPost, "/api/admin/notification/channel/test", map[string]uint{"id": tgCh.ID})
	if resp.Code == 200 {
		t.Fatal("expected telegram 401 failure")
	}
	if strings.Contains(resp.Message, "SUPER_SECRET_BOT_TOKEN") {
		t.Fatalf("bot token leaked in error: %s", resp.Message)
	}

	// 3) Webhook safe JSON template escaping.
	tpl := `{"title":"{{title}}","message":"{{message}}","level":"{{level}}","event":"{{event}}","source":"{{source}}","storage_id":"{{storage_id}}"}`
	rendered, err := renderWebhookTemplate(tpl, Notification{
		Source:    "emby",
		Event:     EventAuth,
		Level:     LevelError,
		Title:     "Bad \"quote\" \\ slash",
		Message:   "Line 1\nLine 2\t<tag>&end",
		StorageID: 12,
	})
	if err != nil {
		t.Fatalf("render template: %v", err)
	}
	var parsed map[string]string
	if err := json.Unmarshal(rendered, &parsed); err != nil {
		t.Fatalf("rendered JSON invalid %s: %v", string(rendered), err)
	}
	if parsed["title"] != "Bad \"quote\" \\ slash" || parsed["message"] != "Line 1\nLine 2\t<tag>&end" || parsed["storage_id"] != "12" {
		t.Fatalf("unexpected parsed webhook body: %+v", parsed)
	}

	// Webhook mock delivery using a public-looking URL routed to mock via Transport.
	whCh := NotificationChannel{
		Name:     "wh",
		Type:     ChannelWebhook,
		Enabled:  true,
		URL:      "https://hooks.example.com/ok?token=WEBHOOK_SECRET_URL",
		Headers:  `{"X-Secret-Auth":"HEADER_SECRET_VALUE"}`,
		Template: tpl,
	}
	d.Create(&whCh)
	httpClientOverride = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.URL.Scheme = "http"
			clone.URL.Host = strings.TrimPrefix(mock.URL, "http://")
			return mock.Client().Transport.RoundTrip(clone)
		}),
		Timeout:       5 * time.Second,
		CheckRedirect: defaultSafeClient.CheckRedirect,
	}
	_, resp = doJSON(t, r, http.MethodPost, "/api/admin/notification/channel/test", map[string]uint{"id": whCh.ID})
	if resp.Code != 200 {
		t.Fatalf("webhook test failed: %+v", resp)
	}
	mu.Lock()
	if whHeader != "HEADER_SECRET_VALUE" || !json.Valid(whBody) {
		t.Fatalf("unexpected webhook req header=%q body=%s", whHeader, string(whBody))
	}
	mu.Unlock()

	// Webhook redirect is blocked and does not leak secrets.
	d.Model(&whCh).Update("url", "https://hooks.example.com/redirect?token=WEBHOOK_SECRET_URL")
	_, resp = doJSON(t, r, http.MethodPost, "/api/admin/notification/channel/test", map[string]uint{"id": whCh.ID})
	if resp.Code == 200 {
		t.Fatal("expected webhook redirect to be blocked")
	}
	if strings.Contains(resp.Message, "WEBHOOK_SECRET_URL") || strings.Contains(resp.Message, "HEADER_SECRET_VALUE") {
		t.Fatalf("webhook secret leaked: %s", resp.Message)
	}
	_ = whStatus
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestWorkerRetriesRecoveryRetryAPIAndRetention(t *testing.T) {
	d, r := setupTestEnv(t)

	var attempts atomic.Int32
	var shouldSucceed atomic.Bool
	httpClientOverride = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts.Add(1)
			status := http.StatusInternalServerError
			if shouldSucceed.Load() {
				status = http.StatusOK
			}
			return &http.Response{
				StatusCode: status,
				Body:       http.NoBody,
				Header:     make(http.Header),
			}, nil
		}),
		Timeout:       5 * time.Second,
		CheckRedirect: defaultSafeClient.CheckRedirect,
	}

	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return base }

	ch := NotificationChannel{
		Name:    "wh",
		Type:    ChannelWebhook,
		Enabled: true,
		URL:     "https://hooks.example.com/outbox",
	}
	d.Create(&ch)

	// Rule restricts to specific channel ID; another enabled channel should NOT receive it.
	other := NotificationChannel{
		Name:    "wh-other",
		Type:    ChannelWebhook,
		Enabled: true,
		URL:     "https://hooks.example.com/other",
	}
	d.Create(&other)
	_, ruleResp := doJSON(t, r, http.MethodPost, "/api/admin/notification/rule/save", map[string]interface{}{
		"rules": []RuleDTO{{
			Event:         EventFailed,
			Inbox:         true,
			Push:          true,
			ChannelIDs:    []uint{ch.ID},
			IntervalHours: 24,
		}},
	})
	if ruleResp.Code != 200 {
		t.Fatalf("save rule failed: %+v", ruleResp)
	}

	// Emit failure notification -> creates 1 pending delivery for ch only.
	if err := Emit(Event{Source: "emby", Event: EventFailed, Level: LevelError, Title: "outage", StorageID: 9}); err != nil {
		t.Fatal(err)
	}

	var del NotificationDelivery
	if err := d.First(&del).Error; err != nil {
		t.Fatalf("expected delivery: %v", err)
	}
	if del.ChannelID != ch.ID {
		t.Fatalf("expected delivery for ch=%d, got %d", ch.ID, del.ChannelID)
	}

	// Simulate crash recovery: mark delivery in_flight=true, then start worker.
	d.Model(&del).UpdateColumn("in_flight", true)
	if err := recoverInFlight(d); err != nil {
		t.Fatal(err)
	}

	// Attempt 1 fails -> schedules +1m.
	processDueDeliveries(context.Background(), d)
	d.First(&del, del.ID)
	if del.Status != DeliveryPending || del.Attempts != 1 || !del.NextRetryAt.Equal(base.Add(time.Minute)) {
		t.Fatalf("after attempt 1: %+v", del)
	}

	// Attempt 2 at +1m fails -> schedules +5m.
	t2 := base.Add(time.Minute)
	nowFunc = func() time.Time { return t2 }
	processDueDeliveries(context.Background(), d)
	d.First(&del, del.ID)
	if del.Status != DeliveryPending || del.Attempts != 2 || !del.NextRetryAt.Equal(t2.Add(5*time.Minute)) {
		t.Fatalf("after attempt 2: %+v", del)
	}

	// Attempt 3 at +6m fails -> schedules +30m.
	t3 := t2.Add(5 * time.Minute)
	nowFunc = func() time.Time { return t3 }
	processDueDeliveries(context.Background(), d)
	d.First(&del, del.ID)
	if del.Status != DeliveryPending || del.Attempts != 3 || !del.NextRetryAt.Equal(t3.Add(30*time.Minute)) {
		t.Fatalf("after attempt 3: %+v", del)
	}

	// Attempt 4 at +36m fails -> permanently marked failed.
	t4 := t3.Add(30 * time.Minute)
	nowFunc = func() time.Time { return t4 }
	processDueDeliveries(context.Background(), d)
	d.First(&del, del.ID)
	if del.Status != DeliveryFailed || del.Attempts != 4 {
		t.Fatalf("after attempt 4: %+v", del)
	}

	// Check delivery list API.
	_, dlResp := doJSON(t, r, http.MethodGet, "/api/admin/notification/delivery/list?page=1&per_page=20", nil)
	dl := decodeData[listDeliveryResult](t, dlResp)
	if dl.Total != 1 || len(dl.Content) != 1 || dl.Content[0].Status != DeliveryFailed {
		t.Fatalf("unexpected delivery list: %+v", dl)
	}

	// Manual retry via API + Start/Wait lifecycle sends successfully!
	shouldSucceed.Store(true)
	workerPollInterval = 20 * time.Millisecond
	retentionInterval = time.Hour

	_, retryResp := doJSON(t, r, http.MethodPost, "/api/admin/notification/delivery/retry", map[string]uint{"id": del.ID})
	if retryResp.Code != 200 {
		t.Fatalf("retry failed: %+v", retryResp)
	}

	// Insert an old notification and delivery (>90d) to verify retention prune on Start.
	oldTime := t4.Add(-91 * 24 * time.Hour)
	oldNotif := Notification{Source: "emby", Event: EventAuth, Level: LevelError, Title: "old", CreatedAt: oldTime, UpdatedAt: oldTime}
	d.Create(&oldNotif)
	oldDel := NotificationDelivery{NotificationID: oldNotif.ID, ChannelID: ch.ID, Status: DeliverySent, CreatedAt: oldTime, UpdatedAt: oldTime}
	d.Create(&oldDel)

	ctx, cancel := context.WithCancel(context.Background())
	Start(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		d.First(&del, del.ID)
		if del.Status == DeliverySent {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel()
	Wait()

	if del.Status != DeliverySent || del.Attempts != 1 {
		t.Fatalf("expected manual retry sent with attempts=1, got %+v", del)
	}
	var oldCount int64
	d.Model(&Notification{}).Where("id = ?", oldNotif.ID).Count(&oldCount)
	if oldCount != 0 {
		t.Fatalf("expected 91d old notification pruned, count=%d", oldCount)
	}
	var oldDelCount int64
	d.Model(&NotificationDelivery{}).Where("id = ?", oldDel.ID).Count(&oldDelCount)
	if oldDelCount != 0 {
		t.Fatalf("expected 91d old delivery pruned, count=%d", oldDelCount)
	}
}

func TestPushOnlyHiddenAndDeletedRuleChannelIsolation(t *testing.T) {
	d, r := setupTestEnv(t)

	ch1 := NotificationChannel{Name: "c1", Type: ChannelWebhook, Enabled: true, URL: "https://hooks.example.com/1"}
	ch2 := NotificationChannel{Name: "c2", Type: ChannelWebhook, Enabled: true, URL: "https://hooks.example.com/2"}
	d.Create(&ch1)
	d.Create(&ch2)

	_, ruleResp := doJSON(t, r, http.MethodPost, "/api/admin/notification/rule/save", map[string]interface{}{
		"rules": []RuleDTO{{
			Event:         EventExpiring,
			Inbox:         false,
			Push:          true,
			ChannelIDs:    []uint{ch1.ID},
			IntervalHours: 24,
		}},
	})
	if ruleResp.Code != 200 {
		t.Fatalf("save rule failed: %+v", ruleResp)
	}

	if err := Emit(Event{Source: "emby", Event: EventExpiring, Level: LevelWarning, Title: "soon", StorageID: 3}); err != nil {
		t.Fatal(err)
	}
	// Inbox should remain empty and unread=0, while 1 delivery exists for ch1.
	_, listResp := doJSON(t, r, http.MethodGet, "/api/admin/notification/list?unread=false", nil)
	list := decodeData[listNotificationResult](t, listResp)
	if list.Total != 0 || list.Unread != 0 {
		t.Fatalf("expected hidden push-only notif excluded from inbox, got %+v", list)
	}
	var dels []NotificationDelivery
	d.Find(&dels)
	if len(dels) != 1 || dels[0].ChannelID != ch1.ID {
		t.Fatalf("expected 1 delivery for ch1, got %+v", dels)
	}

	// Delete ch1 -> rule still has [ch1.ID], so next emit must NOT expand to ch2.
	_, delResp := doJSON(t, r, http.MethodPost, "/api/admin/notification/channel/delete", map[string]uint{"id": ch1.ID})
	if delResp.Code != 200 {
		t.Fatalf("delete ch1 failed: %+v", delResp)
	}
	if err := Emit(Event{Source: "emby", Event: EventExpiring, Level: LevelWarning, Title: "soon2", StorageID: 4}); err != nil {
		t.Fatal(err)
	}
	d.Find(&dels)
	if len(dels) != 0 {
		t.Fatalf("expected 0 deliveries (pending ch1 deleted, ch2 not targeted), got %+v", dels)
	}
}
