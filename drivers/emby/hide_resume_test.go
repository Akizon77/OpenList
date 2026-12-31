package emby

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

func TestRemoveHidesOnlyResumeEntries(t *testing.T) {
	var hidden atomic.Bool
	var resumeCalls atomic.Int32
	var writes atomic.Int32
	const position = 123450000
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /Users/test-user/Views":
			io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
		case "GET /Users/test-user/Items/Resume":
			resumeCalls.Add(1)
			if hidden.Load() {
				io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
				return
			}
			io.WriteString(w, `{"Items":[{"Id":"ep3","Type":"Episode","SeriesName":"Show","SeriesId":"series","SeasonId":"season","ParentIndexNumber":2,"UserData":{"LastPlayedDate":"2026-12-01T12:00:00Z","PlaybackPositionTicks":123450000}}],"TotalRecordCount":1}`)
		case "GET /Users/test-user/Items":
			io.WriteString(w, `{"Items":[{"Id":"ep3","Name":"Episode 3.mkv","Type":"Episode"}],"TotalRecordCount":1}`)
		case "POST /Users/test-user/Items/ep3/HideFromResume":
			writes.Add(1)
			body, _ := io.ReadAll(r.Body)
			if len(body) != 0 || r.URL.Query().Get("Hide") != "true" || r.URL.Query().Get("api_key") != "test-token" || len(r.URL.Query()) != 2 {
				t.Errorf("expected only Hide=true and authentication, body=%q query=%v", body, r.URL.Query())
			}
			hidden.Store(true)
			_ = json.NewEncoder(w).Encode(embyUserData{PlaybackPositionTicks: position})
		case "GET /Users/test-user/Items/ep3":
			io.WriteString(w, `{"Id":"ep3","UserData":{"PlaybackPositionTicks":123450000}}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	d := newTestEmby(server)
	d.Status = op.WORK
	d.MountPath = "/resume-hide"
	d.CacheExpiration = 30
	t.Cleanup(func() { op.Cache.DeleteDirectoryTree(d, "/") })
	ctx := context.Background()
	list := func(parent string) []model.Obj {
		t.Helper()
		entries, err := op.List(ctx, d, parent, model.ListArgs{SkipHook: true})
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}
	root := list(ResumePath)
	if len(root) != 1 || !IsResumeEntry(root[0]) {
		t.Fatalf("root = %v", root)
	}
	folder := path.Join(ResumePath, root[0].GetName())
	episodes := list(folder)
	if len(episodes) != 1 || IsResumeEntry(episodes[0]) || !model.IsResumeCurrent(episodes[0]) {
		t.Fatal("episode should be marked current but not removable")
	}
	for _, obj := range []model.Obj{
		model.UnwrapObjName(episodes[0]), &model.Object{ID: "ep3", Path: folder + "/file.mkv"},
		&model.Object{ID: embyResumeFolderID, IsFolder: true}, &model.Object{ID: sidecarIDPrefix + "fake"},
	} {
		if err := d.Remove(ctx, obj); err == nil {
			t.Fatalf("accepted non-entry %#v", obj)
		}
	}
	if writes.Load() != 0 {
		t.Fatal("unexpected upstream write")
	}
	if err := op.Remove(ctx, d, folder); err != nil {
		t.Fatal(err)
	}
	if len(list(ResumePath)) != 0 || resumeCalls.Load() != 2 || writes.Load() != 1 {
		t.Fatal("resume cache was not refreshed")
	}
	if _, err := op.List(ctx, d, folder, model.ListArgs{SkipHook: true}); err == nil {
		t.Fatal("cached season still visible")
	}
	detail, err := d.getItemDetail(ctx, "ep3")
	if err != nil || detail.UserData.PlaybackPositionTicks != position {
		t.Fatal("playback position changed")
	}
}

func TestResumeHideErrorDoesNotLeakOrRemoveMovie(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /Users/test-user/Views":
			io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
		case "GET /Users/test-user/Items/Resume":
			calls.Add(1)
			io.WriteString(w, `{"Items":[{"Id":"movie","Name":"Movie.mkv","Type":"Movie","UserData":{"LastPlayedDate":"2026-12-01T12:00:00Z"}}],"TotalRecordCount":1}`)
		case "GET /Users/test-user/Items":
			if r.URL.Query().Get("Ids") != "movie" {
				t.Errorf("unexpected batch: %s", r.URL)
			}
			io.WriteString(w, `{"Items":[{"Id":"movie","MediaSources":[{"Container":"mkv"}]}]}`)
		case "POST /Users/test-user/Items/movie/HideFromResume":
			http.Error(w, "private-token", 403)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	d := newTestEmby(server)
	d.Status = op.WORK
	d.MountPath = "/resume-hide-failure"
	d.CacheExpiration = 30
	t.Cleanup(func() { op.Cache.DeleteDirectoryTree(d, "/") })
	ctx := context.Background()
	err := op.Remove(ctx, d, ResumePath+"/Movie (IDmovie).mkv")
	if err == nil || strings.Contains(err.Error(), "private-token") {
		t.Fatalf("unexpected hide error: %v", err)
	}
	items, err := op.List(ctx, d, ResumePath, model.ListArgs{SkipHook: true})
	if err != nil || len(items) != 1 || calls.Load() != 1 {
		t.Fatalf("failed hide changed listing: %v %v", items, err)
	}
}
