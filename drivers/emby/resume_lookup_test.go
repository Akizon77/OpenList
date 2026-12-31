package emby

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

func TestResumeMixedOrderAndSidecars(t *testing.T) {
	var items []embyItem
	var ids []string
	for i := range 40 {
		id := strconv.Itoa(i)
		if i%8 == 0 {
			ids = append(ids, "m"+id)
			items = append(items, embyItem{ID: "m" + id, Name: "Movie.strm", Type: "Movie"})
		}
		items = append(items, embyItem{ID: "e" + id, Type: "Episode", SeriesID: "series" + id, SeriesName: "Show", SeasonID: "s" + id, ParentIndex: intPointer(1)})
	}
	items[1].UserData.LastPlayedDate = "not-a-date"
	items[1].DateCreated = "2024-07-01T13:00:00Z"
	items[2].UserData.LastPlayedDate = "2026-01-01T13:00:00Z"
	items[2].DateCreated = "2025-02-01T13:00:00Z"
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch path.Base(r.URL.Path) {
		case "Views":
			_, _ = w.Write([]byte(`{"Items":[],"TotalRecordCount":0}`))
		case "Resume":
			requests++
			_ = json.NewEncoder(w).Encode(listResp{Items: items, TotalRecordCount: intPointer(len(items))})
		case "Items":
			requests++
			q := r.URL.Query()
			if q.Get("Ids") != strings.Join(ids, ",") || q.Get("Limit") != "5" || !strings.Contains(q.Get("Fields"), "MediaStreams") || !strings.Contains(q.Get("Fields"), "MediaSources") {
				t.Errorf("unexpected media request: %s", r.URL)
			}
			var files []embyItem
			for _, id := range slices.Backward(ids) {
				files = append(files, embyItem{ID: id, Name: "Different name", MediaSources: []embyMediaSource{{ID: "src" + id, Container: "mkv", MediaStreams: []embyMediaStream{
					{Index: 1, Type: "Subtitle", IsExternal: true, Codec: "srt", DisplayTitle: "English"},
					{Index: 2, Type: "Audio", IsExternal: true, Codec: "aac", DisplayTitle: "Audio", DeliveryURL: "/audio.aac"},
				}}}})
			}
			_ = json.NewEncoder(w).Encode(listResp{Items: files})
		default:
			t.Errorf("unexpected lookup %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	d := newTestEmby(server)
	d.MountPath = "/" + t.Name()
	d.Status = op.WORK
	d.CacheExpiration = 30
	d.Sort = model.Sort{OrderBy: "modified", OrderDirection: "desc", ExtractFolder: "front"}
	t.Cleanup(func() { op.Cache.DeleteDirectoryTree(d, "/") })
	for range 2 {
		files, err := op.List(context.Background(), d, ResumePath, model.ListArgs{SkipHook: true})
		if err != nil || len(files) != 55 || requests != 2 {
			t.Fatalf("requests=%d files=%d err=%v", requests, len(files), err)
		}
		if !files[0].ModTime().IsZero() || files[3].ModTime().Format(time.RFC3339) != items[1].DateCreated || files[4].ModTime().Format(time.RFC3339) != items[2].UserData.LastPlayedDate {
			t.Fatal("missing, malformed or valid playback time incorrectly handled")
		}
		pos := 0
		for _, it := range items {
			obj := files[pos]
			pos++
			if it.isEpisode() {
				if !obj.IsDir() || obj.GetID() != it.SeasonID {
					t.Fatalf("wrong season at %d", pos)
				}
				continue
			}
			if obj.GetName() != "Movie (ID"+it.ID+").mkv" || !IsResumeEntry(obj) {
				t.Fatalf("movie: %s", obj.GetName())
			}
			for _, kind := range []string{"subtitle", "audio"} {
				ref, ok := decodeSidecarRef(files[pos].GetID())
				if !ok || ref.ItemID != it.ID || ref.Kind != kind || IsResumeEntry(files[pos]) {
					t.Fatalf("sidecar: %+v", ref)
				}
				pos++
			}
		}
	}
}

func TestResumeFileBatchesAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		status                   int
		wantBatches, wantDetails int
	}{
		{"missing one in each batch", 200, 2, 2},
		{"unsupported", 400, 1, 51},
		{"unauthorized", 401, 1, 0},
		{"forbidden", 403, 1, 0},
		{"throttled", 429, 1, 0},
		{"unavailable", 503, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var batches, details int
			files := []embyItem{{ID: "ready", MediaSources: []embyMediaSource{{Container: "avi"}}}}
			for i := range 51 {
				files = append(files, embyItem{ID: fmt.Sprint(i)})
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if path.Base(r.URL.Path) == "Items" {
					batches++
					ids := strings.Split(r.URL.Query().Get("Ids"), ",")
					if len(ids) != min(50, 51-(batches-1)*50) || slices.Contains(ids, "ready") {
						t.Errorf("wrong batch %v", ids)
					}
					if tc.status != 200 {
						w.WriteHeader(tc.status)
						return
					}
					var page listResp
					for _, id := range ids[1:] {
						page.Items = append(page.Items, embyItem{ID: id, MediaSources: []embyMediaSource{{Container: "mp4"}}})
					}
					_ = json.NewEncoder(w).Encode(page)
					return
				}
				details++
				id := path.Base(r.URL.Path)
				if tc.status == 200 && id != "0" && id != "50" {
					t.Errorf("unnecessary fallback: %s", r.URL)
				}
				_ = json.NewEncoder(w).Encode(embyItem{ID: id, MediaSources: []embyMediaSource{{Container: "mkv"}}})
			}))
			defer server.Close()
			newTestEmby(server).fillResumeFiles(context.Background(), files)
			if batches != tc.wantBatches || details != tc.wantDetails {
				t.Fatalf("batches=%d details=%d", batches, details)
			}
			if tc.wantDetails > 0 {
				for _, f := range files {
					if len(f.MediaSources) != 1 {
						t.Fatalf("incomplete file %v", f.ID)
					}
				}
			}
		})
	}
}

func TestResumeSeasonLookupStopsOnThrottle(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch path.Base(r.URL.Path) {
		case "Resume":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"1","Type":"Episode","SeasonId":"s","SeriesName":"Show","ParentIndexNumber":0},{"Id":"2","Type":"Episode","SeasonId":"s"},{"Id":"3","Type":"Movie","Name":"Movie.mp4"}],"TotalRecordCount":3}`))
		case "1":
			w.WriteHeader(429)
		default:
			t.Errorf("extra lookup: %s", r.URL)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	d := newTestEmby(server)
	items, err := d.resumeEntries(context.Background(), true)
	if err != nil || len(items) != 2 || !items[0].IsFolder || items[0].resumeEpisodeID != "1" || items[1].ID != "3" || calls != 2 {
		t.Fatalf("err=%v calls=%d items=%v", err, calls, items)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.resumeLookup(ctx, "3", embyItemFields, nil, &embyItem{}); !errors.Is(err, context.Canceled) || calls != 2 {
		t.Fatal("cancellation failed")
	}
}

func TestPreserveListOrderOnlyUnderResume(t *testing.T) {
	d := &Emby{}
	for dir, want := range map[string]bool{"/": false, ResumePath: true, ResumePath + "/Show/": true, ResumePath + "/Show/More": false, "/Library/继续观看": false, ResumePath + "记录": false} {
		if d.PreserveListOrder(dir) != want {
			t.Errorf("wrong preserve order for %q", dir)
		}
	}
}

func TestResumeSeasonOnlyLoadsOnOpen(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		q := r.URL.Query()
		switch path.Base(r.URL.Path) {
		case "Resume":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"absent","Type":"Episode","SeasonId":"season","SeriesId":"series","SeriesName":"Show","ParentIndexNumber":1}],"TotalRecordCount":1}`))
		case "Items":
			if q.Get("ParentId") != "season" || q.Get("Recursive") != "false" || q.Get("Fields") != embyItemFields {
				t.Errorf("unexpected season request %s", r.URL)
			}
			_, _ = w.Write([]byte(`{"Items":[{"Id":"a","Name":"Extra A"},{"Id":"2","Name":"Second","IndexNumber":2},{"Id":"b","Name":"Extra B"},{"Id":"1","Name":"First","IndexNumber":1}],"TotalRecordCount":4}`))
		default:
			t.Errorf("unexpected endpoint %s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	d := newTestEmby(server)
	items, err := d.List(context.Background(), &model.Object{ID: embyResumeFolderID, Path: ResumePath}, model.ListArgs{})
	if err != nil || len(items) != 1 || requests != 1 {
		t.Fatalf("root: %d calls, %d entries, %v", requests, len(items), err)
	}
	files, err := d.List(context.Background(), items[0], model.ListArgs{})
	if err != nil || len(files) != 4 || requests != 2 {
		t.Fatalf("season: %d calls, %d entries, %v", requests, len(files), err)
	}
	for i, id := range []string{"1", "2", "a", "b"} {
		if files[i].GetID() != id || model.IsResumeCurrent(files[i]) {
			t.Fatalf("unexpected season item %d: %+v", i, files[i])
		}
	}
}
