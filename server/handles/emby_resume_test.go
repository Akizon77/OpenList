package handles

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/drivers/emby"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

type resumeMarker struct{ *model.Object }

func (*resumeMarker) IsResumeCurrent() bool { return true }

func TestResumeFlagIsOptionalListMetadata(t *testing.T) {
	op.Cache.SetSetting(conf.SignAll, &model.SettingItem{Key: conf.SignAll, Value: "false"})
	t.Cleanup(op.Cache.ClearAll)
	objs := []model.Obj{&model.Object{Name: "E02.mkv"}, &resumeMarker{&model.Object{Name: "E03.mkv"}}}
	model.WrapObjsName(objs)
	data, err := json.Marshal(toObjsResp(objs, "/继续观看/Show", false))
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	if err = json.Unmarshal(data, &rows); err != nil {
		t.Fatal(err)
	}
	if _, exists := rows[0]["is_resume_current"]; exists || rows[1]["is_resume_current"] != true || rows[1]["name"] != "E03.mkv" {
		t.Fatalf("unexpected list metadata: %s", data)
	}
}

func TestHideEmbyResumeValidatesBatchAndScope(t *testing.T) {
	var seriesWrites, movieWrites atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /Users/test/Views":
			io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
		case "GET /Users/test/Items/Resume":
			io.WriteString(w, `{"Items":[
   {"Id":"ep3","Type":"Episode","SeriesName":"Show","SeriesId":"series","SeasonId":"season","ParentIndexNumber":2,"UserData":{"LastPlayedDate":"2026-12-01T12:00:00Z"}},
   {"Id":"movie","Type":"Movie","Name":"Movie.mkv","UserData":{"LastPlayedDate":"2026-11-01T12:00:00Z"}}
  ],"TotalRecordCount":2}`)
		case "POST /Users/test/Items/ep3/HideFromResume":
			seriesWrites.Add(1)
			w.WriteHeader(204)
		case "GET /Users/test/Items":
			if r.URL.Query().Get("Ids") != "movie" {
				t.Errorf("unexpected batch: %s", r.URL)
			}
			io.WriteString(w, `{"Items":[{"Id":"movie","MediaSources":[{"Container":"mkv"}]}]}`)
		case "POST /Users/test/Items/movie/HideFromResume":
			movieWrites.Add(1)
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected upstream call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer upstream.Close()
	previous, previousConfig := base.HttpClient, conf.Conf
	base.HttpClient = upstream.Client()
	t.Cleanup(func() { base.HttpClient = previous; conf.Conf = previousConfig; op.Cache.ClearAll() })
	user := setupBackslashTraversalTest(t, t.TempDir(), 1<<7)
	op.Cache.SetSetting(conf.SignAll, &model.SettingItem{Key: conf.SignAll, Value: "false"})
	mount := user.BasePath + "/emby"
	addition, _ := json.Marshal(map[string]string{"url": upstream.URL, "api_key": "test-key", "user_id": "test"})
	id, err := op.CreateStorage(context.Background(), model.Storage{Driver: "Emby", MountPath: mount, CacheExpiration: 30, Addition: string(addition)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = op.DeleteStorageById(context.Background(), id) })
	const dir = "/emby/继续观看"
	const season = "Show 第2季 (IDseason)"
	const movie = "Movie (IDmovie).mkv"
	check := func(want int, folder string, names ...string) {
		t.Helper()
		resp := invokeHandler(t, user, map[string]any{"dir": folder, "names": names}, FsHideEmbyResume)
		var result struct {
			Code int `json:"code"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil || result.Code != want {
			t.Fatalf("expected code %d, got %s", want, resp.Body.String())
		}
	}
	user.Permission = 0
	check(403, dir, movie)
	user.Permission = 1 << 7
	check(403, "/继续观看", movie)
	check(403, dir+"/"+season, "Episode 3")
	check(403, dir, "../"+movie)
	check(409, dir, movie, "not an entry")
	if movieWrites.Load() != 0 || seriesWrites.Load() != 0 {
		t.Fatal("invalid batch reached upstream")
	}
	d, err := op.GetStorageByMountPath(mount)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := op.List(context.Background(), d, emby.ResumePath, model.ListArgs{SkipHook: true})
	if err != nil {
		t.Fatal(err)
	}
	rows := toObjsResp(entries, dir, false)
	if len(rows) != 2 || !rows[0].IsResumeEntry || !rows[1].IsResumeEntry {
		t.Fatalf("missing resume metadata: %+v", rows)
	}
	resp := invokeHandler(t, user, map[string]any{"path": dir, "page": 2, "per_page": 1}, FsListSplit)
	var list struct {
		Code int        `json:"code"`
		Data FsListResp `json:"data"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &list); err != nil || list.Code != 200 || !list.Data.PreserveOrder || list.Data.Total != 2 || len(list.Data.Content) != 1 || list.Data.Content[0].Name != movie {
		t.Fatalf("unexpected paginated resume listing: %s", resp.Body.String())
	}
	check(200, dir, movie, season, movie)
	if movieWrites.Load() != 1 || seriesWrites.Load() != 1 {
		t.Fatal("expected one hide per selected entry")
	}
}
