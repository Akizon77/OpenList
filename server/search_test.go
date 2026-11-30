package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	_ "github.com/OpenListTeam/OpenList/v4/drivers/emby"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/server/common"
	"github.com/OpenListTeam/OpenList/v4/server/handles"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestNativeSearchWithoutLocalIndex(t *testing.T) {
	database, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}

	previousConf := conf.Conf
	previousClient := base.HttpClient
	previousMode := gin.Mode()
	t.Cleanup(func() {
		conf.Conf = previousConf
		base.HttpClient = previousClient
		gin.SetMode(previousMode)
		op.Cache.ClearAll()
	})

	conf.Conf = conf.DefaultConfig(t.TempDir())
	db.Init(database)
	op.Cache.SetSetting(conf.SearchIndex, &model.SettingItem{Key: conf.SearchIndex, Value: "none"})
	gin.SetMode(gin.TestMode)

	router := gin.New()
	user := &model.User{ID: 2, BasePath: "/", Role: model.GENERAL}
	router.GET("/api/public/settings", handles.PublicSettings)
	_fs(router.Group("/api/fs", func(c *gin.Context) {
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), conf.UserKey, user))
	}))
	admin(router.Group("/api/admin"))

	getPublicSettings := func() map[string]string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/public/settings", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var response common.Resp[map[string]string]
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatalf("invalid settings response: %v, body: %s", err, w.Body.String())
		}
		if response.Code != 200 {
			t.Fatalf("public settings code = %d, want 200", response.Code)
		}
		return response.Data
	}

	type searchPage struct {
		Content []model.SearchNode `json:"content"`
		Total   int64              `json:"total"`
	}
	call := func(method, reqPath string, payload any) common.Resp[searchPage] {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, reqPath, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		var response common.Resp[searchPage]
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatalf("invalid API response: %v, body: %s", err, w.Body.String())
		}
		return response
	}

	searchReq := handles.SearchReq{
		SearchReq: model.SearchReq{
			Parent:   "/native",
			Keywords: "movie",
			PageReq:  model.PageReq{Page: 1, PerPage: 10},
		},
	}

	// Without local index or native mounts, search is unavailable and /api/fs/search returns 404.
	if got := getPublicSettings()["search_available"]; got != "false" {
		t.Fatalf("search_available without index or mount = %q, want false", got)
	}
	if resp := call(http.MethodPost, "/api/fs/search", searchReq); resp.Code != 404 {
		t.Fatalf("search without index or mount = %+v, want 404", resp)
	}

	embyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Users/demo/Items" || r.URL.Query().Get("ParentId") != "1" || r.URL.Query().Get("SearchTerm") != "movie" {
			t.Errorf("unexpected Emby request: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprint(w, `{"Items":[{"Id":"2","ParentId":"1","Name":"Movie.mp4","Size":40},{"Id":"3","ParentId":"1","Name":"Private Movies","IsFolder":true}],"TotalRecordCount":2}`)
	}))
	t.Cleanup(embyServer.Close)
	base.HttpClient = embyServer.Client()

	addition, err := json.Marshal(map[string]string{
		"url":            embyServer.URL,
		"api_key":        "test-key",
		"user_id":        "demo",
		"root_folder_id": "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	storageID, err := op.CreateStorage(context.Background(), model.Storage{
		MountPath:    "/native",
		Driver:       "Emby",
		DisableIndex: true,
		Addition:     string(addition),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.DeleteStorageById(context.Background(), storageID); err != nil {
			t.Error(err)
		}
	})

	meta := &model.Meta{Path: "/native/Private Movies (ID3)", Password: "test-password"}
	if err := op.CreateMeta(meta); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.DeleteMetaById(meta.ID); err != nil {
			t.Error(err)
		}
	})

	// With a working Emby mount, public settings advertise search_available even when search_index is none.
	if got := getPublicSettings()["search_available"]; got != "true" {
		t.Fatalf("search_available with native mount = %q, want true", got)
	}

	// Without password, the protected folder is filtered out.
	resp := call(http.MethodPost, "/api/fs/search", searchReq)
	if resp.Code != 200 {
		t.Fatalf("native search code = %d, want 200 (%+v)", resp.Code, resp)
	}
	wantPublic := model.SearchNode{Parent: "/native", Name: "Movie (ID2).mp4", Size: 40}
	if resp.Data.Total != 1 || len(resp.Data.Content) != 1 || resp.Data.Content[0] != wantPublic {
		t.Fatalf("native search data = %+v, want only %+v", resp.Data, wantPublic)
	}

	// With password, both items are returned.
	searchReq.Password = "test-password"
	resp = call(http.MethodPost, "/api/fs/search", searchReq)
	if resp.Code != 200 || resp.Data.Total != 2 {
		t.Fatalf("native search with password = %+v, want 200 with 2 items", resp)
	}

	// Searching a path outside any native mount without local index returns 404.
	searchReq.Parent = "/other"
	if resp := call(http.MethodPost, "/api/fs/search", searchReq); resp.Code != 404 {
		t.Fatalf("search outside native mount = %+v, want 404", resp)
	}

	// Admin index management endpoints still require local index to be enabled.
	if resp := call(http.MethodGet, "/api/admin/index/progress", nil); resp.Code != 404 {
		t.Fatalf("admin index endpoint without index = %+v, want 404", resp)
	}
}
