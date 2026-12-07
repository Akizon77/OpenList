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

func contextWithUser(ctx context.Context, user *model.User) context.Context {
	return context.WithValue(ctx, conf.UserKey, user)
}
