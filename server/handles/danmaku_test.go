package handles

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/danmaku"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/gin-gonic/gin"
)

func TestFsDanmakuSearchRejectsDisabledFeature(t *testing.T) {
	gin.SetMode(gin.TestMode)
	op.Cache.SetSetting(conf.DanmakuEnabled, &model.SettingItem{
		Key:   conf.DanmakuEnabled,
		Value: "false",
	})
	t.Cleanup(op.Cache.ClearAll)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(
		http.MethodPost,
		"/api/fs/danmaku/search",
		strings.NewReader(`{"path":"/video.mp4"}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")
	FsDanmakuSearch(c)

	var response struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Code != 403 {
		t.Fatalf("code = %d, want 403", response.Code)
	}
}

func TestFsDanmakuSearchRejectsDisabledGuest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	op.Cache.SetSetting(conf.DanmakuEnabled, &model.SettingItem{
		Key:   conf.DanmakuEnabled,
		Value: "true",
	})
	t.Cleanup(op.Cache.ClearAll)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(
		http.MethodPost,
		"/api/fs/danmaku/search",
		strings.NewReader(`{"path":"/video.mp4"}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")
	guest := &model.User{
		Role:     model.GUEST,
		Disabled: true,
		BasePath: "/",
	}
	c.Request = c.Request.WithContext(
		contextWithUser(c.Request.Context(), guest),
	)
	FsDanmakuSearch(c)

	var response struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Code != 401 {
		t.Fatalf("code = %d, want 401", response.Code)
	}
}

func TestAuthorizeDanmakuPathRejectsPathTraversal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/fs/danmaku/search", nil)
	user := &model.User{
		Role:     model.GENERAL,
		BasePath: "/allowed",
	}
	c.Request = c.Request.WithContext(
		contextWithUser(c.Request.Context(), user),
	)

	if authorizeDanmakuPath(c, "../outside/video.mp4", "") {
		t.Fatal("authorizeDanmakuPath() = true, want false")
	}
	var response struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Code != 403 {
		t.Fatalf("code = %d, want 403", response.Code)
	}
}

func TestBuildDanmakuSearchInputForwardsPathAndResolvesMultiLevelDirectory(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/search/episodes" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if got := r.URL.Query().Get("anime"); got != "葬送的芙莉莲" {
			t.Fatalf("anime query = %q, want 葬送的芙莉莲", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"animes": []any{map[string]any{
				"animeId":    1,
				"animeTitle": "葬送的芙莉莲",
				"type":       "tvseries",
				"episodes": []any{
					map[string]any{"episodeId": 105, "episodeTitle": "第5话 死者的幻影"},
				},
			}},
		})
	}))
	defer server.Close()

	client, err := danmaku.NewClient(server.URL, server.Client())
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	input := buildDanmakuSearchInput(DanmakuSearchReq{
		Path: "/Anime/葬送的芙莉莲/Season 1/05.mkv",
	})
	if input.Path != "/Anime/葬送的芙莉莲/Season 1/05.mkv" {
		t.Fatalf("input.Path = %q", input.Path)
	}
	if input.Media == nil || input.Media.Name != "05.mkv" || input.Media.ParentName != "Season 1" {
		t.Fatalf("input.Media = %#v", input.Media)
	}

	result, err := danmaku.NewService(client).Search(context.Background(), input)
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if result.Status != danmaku.MatchStatusMatched || result.EpisodeID != 105 || result.SuggestedQuery != "葬送的芙莉莲 S01E05" {
		t.Fatalf("result = %#v", result)
	}
}

func TestBuildDanmakuSearchInputHandlesPercentEncodedAirdatePath(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/search/episodes" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if got := r.URL.Query().Get("anime"); got != "葬送的芙莉莲" {
			t.Fatalf("anime query = %q, want 葬送的芙莉莲", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"animes": []any{map[string]any{
				"animeId":    1,
				"animeTitle": "葬送的芙莉莲",
				"type":       "tvseries",
				"episodes": []any{
					map[string]any{"episodeId": 109, "episodeTitle": "第9话 断头台阿乌拉"},
				},
			}},
		})
	}))
	defer server.Close()

	client, err := danmaku.NewClient(server.URL, server.Client())
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	input := buildDanmakuSearchInput(DanmakuSearchReq{
		Path: "/GDrive/ani/Bangumi/2023-10_葬送的芙莉莲/[S01E09][北宇治字幕组]%20葬送的芙莉莲%20-%20断头台阿乌拉.mp4",
	})
	result, err := danmaku.NewService(client).Search(context.Background(), input)
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if result.Status != danmaku.MatchStatusMatched || result.EpisodeID != 109 || result.SuggestedQuery != "葬送的芙莉莲 S01E09" {
		t.Fatalf("result = %#v", result)
	}
}

func TestNewDanmakuServiceCachesInstanceAndSupportsPublicOnly(t *testing.T) {
	reset := func() {
		op.Cache.ClearAll()
		danmakuServiceMu.Lock()
		cachedDanmakuService = nil
		cachedDanmakuKey = danmakuServiceKey{}
		danmakuServiceMu.Unlock()
	}
	reset()
	t.Cleanup(reset)

	// Empty danmaku_api_url still works via public provider alone.
	op.Cache.SetSetting(conf.DanmakuApiUrl, &model.SettingItem{Key: conf.DanmakuApiUrl, Value: ""})
	op.Cache.SetSetting(conf.DanmakuPublicFirst, &model.SettingItem{Key: conf.DanmakuPublicFirst, Value: "true"})

	svc1, err := newDanmakuService()
	if err != nil {
		t.Fatalf("newDanmakuService() public-only error = %v", err)
	}
	svc2, err := newDanmakuService()
	if err != nil {
		t.Fatalf("newDanmakuService() cached error = %v", err)
	}
	if svc1 != svc2 {
		t.Fatal("expected cached danmaku service instance to be reused")
	}

	// Changing settings rebuilds the service.
	op.Cache.SetSetting(conf.DanmakuApiUrl, &model.SettingItem{
		Key:   conf.DanmakuApiUrl,
		Value: "https://api.example.com, https://backup.example.com",
	})
	svc3, err := newDanmakuService()
	if err != nil {
		t.Fatalf("newDanmakuService() multi-url error = %v", err)
	}
	if svc3 == svc1 {
		t.Fatal("expected service instance to rebuild after config change")
	}

	// Invalid URL still fails cleanly.
	op.Cache.SetSetting(conf.DanmakuApiUrl, &model.SettingItem{Key: conf.DanmakuApiUrl, Value: "not-a-valid-url"})
	if _, err := newDanmakuService(); err == nil {
		t.Fatal("expected error for invalid danmaku_api_url")
	}
}

func contextWithUser(ctx context.Context, user *model.User) context.Context {
	return context.WithValue(ctx, conf.UserKey, user)
}
