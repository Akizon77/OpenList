package emby

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

func TestSearchEmbyQueryAndRoot(t *testing.T) {
	view := embyItem{ID: "10", Name: "Anime", IsFolder: true}
	movie := embyItem{ID: "20", ParentID: "10", Name: "Movie", Path: "/media/movie.mp4", Size: 40}

	tests := []struct {
		name         string
		rootID       string
		folderFilter string
		wantStart    string
		wantLimit    string
		args         driver.DriverSearchArgs
		items        []embyItem
		want         []model.SearchNode
		wantTotal    int64
	}{
		{
			name:         "default views root",
			folderFilter: "true",
			wantStart:    "1",
			wantLimit:    "1",
			args: driver.DriverSearchArgs{
				Parent:   "/",
				Keywords: " Anime ",
				Scope:    1,
				Page:     2,
				PerPage:  1,
			},
			items:     []embyItem{view},
			want:      []model.SearchNode{{Parent: "/", Name: "Anime (ID10)", IsDir: true}},
			wantTotal: 4,
		},
		{
			name:         "custom root skips out-of-scope items",
			rootID:       "10",
			folderFilter: "false",
			wantStart:    "2",
			wantLimit:    "2",
			args: driver.DriverSearchArgs{
				Parent:   "/",
				Keywords: " Anime ",
				Scope:    2,
				Page:     2,
				PerPage:  2,
			},
			items: []embyItem{
				movie,
				{ID: "outside", ParentID: "other", Name: "Outside.mp4"},
			},
			want:      []model.SearchNode{{Parent: "/", Name: "Movie (ID20).mp4", Size: 40}},
			wantTotal: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/Users/test-user/Items":
					q := r.URL.Query()
					wantParams := map[string]string{
						"SearchTerm":             "Anime",
						"Recursive":              "true",
						"EnableTotalRecordCount": "true",
						"IsFolder":               tt.folderFilter,
						"StartIndex":             tt.wantStart,
						"Limit":                  tt.wantLimit,
						"ParentId":               tt.rootID,
						"Fields":                 embyItemFields + ",ParentId",
					}
					for k, want := range wantParams {
						if got := q.Get(k); got != want {
							t.Errorf("query %s = %q, want %q", k, got, want)
						}
					}
					if q.Has("ParentId") != (tt.rootID != "") {
						t.Errorf("ParentId presence mismatch in query %q", r.URL.RawQuery)
					}
					_ = json.NewEncoder(w).Encode(listResp{
						Items:            tt.items,
						TotalRecordCount: intPointer(4),
					})
				case "/Users/test-user/Views":
					if tt.rootID != "" {
						t.Error("custom root search should not fetch Views")
					}
					_ = json.NewEncoder(w).Encode(listResp{
						Items:            []embyItem{view},
						TotalRecordCount: intPointer(1),
					})
				case "/Items/outside/Ancestors":
					_ = json.NewEncoder(w).Encode([]embyItem{{ID: "other", Name: "Other Library"}})
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			d := newTestEmby(server)
			d.RootFolderID = tt.rootID

			nodes, total, err := d.Search(context.Background(), tt.args)
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if total != tt.wantTotal {
				t.Fatalf("Search() total = %d, want %d", total, tt.wantTotal)
			}
			if !slices.Equal(nodes, tt.want) {
				t.Fatalf("Search() nodes = %#v, want %#v", nodes, tt.want)
			}
		})
	}
}

func TestSearchEmbyPathsMatchListings(t *testing.T) {
	previousMapping := conf.FilenameCharMap
	conf.FilenameCharMap = map[string]string{"/": "|"}
	t.Cleanup(func() { conf.FilenameCharMap = previousMapping })

	view := embyItem{ID: "10", Name: "Anime / TV", IsFolder: true}
	series := embyItem{ID: "20", ParentID: "10", Name: "Frieren", IsFolder: true}
	season := embyItem{ID: "30", ParentID: "20", Name: "Season 1", IsFolder: true}
	ep3 := embyItem{
		ID:           "40",
		ParentID:     "30",
		Name:         "The Journey.strm",
		SeriesName:   "Frieren",
		Size:         12,
		ParentIndex:  intPointer(1),
		IndexNumber:  intPointer(3),
		MediaSources: []embyMediaSource{{Path: "https://media.example/episode.mkv?stream=1"}},
	}
	ep4 := ep3
	ep4.ID = "41"
	ep4.Name = "The Mage.strm"
	ep4.IndexNumber = intPointer(4)
	ep4.MediaSources = []embyMediaSource{{Path: "https://media.example/episode.mkv?stream=1", Size: 2 << 30}}

	var ancestorCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var items []embyItem

		switch r.URL.Path {
		case "/Users/test-user/Views":
			items = []embyItem{view}
		case "/Users/test-user/Items":
			if q.Has("SearchTerm") {
				switch q.Get("ParentId") {
				case "":
					if q.Has("IsFolder") {
						t.Error("scope=0 should not set IsFolder")
					}
					items = []embyItem{ep3, ep4, season}
				case "30":
					items = []embyItem{ep3, ep4}
				default:
					t.Errorf("unexpected search ParentId %q", q.Get("ParentId"))
				}
			} else {
				childrenByParent := map[string][]embyItem{
					"10": {series},
					"20": {season},
					"30": {ep3, ep4},
				}
				items = childrenByParent[q.Get("ParentId")]
			}
		case "/Items/40/Ancestors":
			ancestorCalls.Add(1)
			if q.Get("UserId") != "test-user" {
				t.Errorf("ancestor UserId = %q, want test-user", q.Get("UserId"))
			}
			// Simulate Emby returning ancestors without IsFolder set.
			ancestors := []embyItem{season, series, view}
			ancestors[0].IsFolder = false
			ancestors[1].IsFolder = false
			_ = json.NewEncoder(w).Encode(ancestors)
			return
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}

		_ = json.NewEncoder(w).Encode(listResp{
			Items:            items,
			TotalRecordCount: intPointer(len(items)),
		})
	}))
	defer server.Close()

	d := newTestEmby(server)
	d.Status = op.WORK
	d.MountPath = "/emby-search-test"
	d.CacheExpiration = 30
	t.Cleanup(func() { op.Cache.DeleteDirectoryTree(d, "/") })

	ctx := context.WithValue(context.Background(), conf.SkipHookKey, struct{}{})
	seriesPath := "/Anime | TV (ID10)/Frieren (ID20)"
	seasonPath := seriesPath + "/Season 1 (ID30)"

	args := driver.DriverSearchArgs{
		Parent:   "/",
		Keywords: "Frieren",
		Page:     1,
		PerPage:  10,
	}
	nodes, total, err := d.Search(ctx, args)
	if err != nil {
		t.Fatalf("root Search() error = %v", err)
	}
	want := []model.SearchNode{
		{Parent: seasonPath, Name: "Frieren The Journey - [S01E03] (ID40).mkv", Size: 0},
		{Parent: seasonPath, Name: "Frieren The Mage - [S01E04] (ID41).mkv", Size: 2 << 30},
		{Parent: seriesPath, Name: "Season 1 (ID30)", IsDir: true},
	}
	if total != 3 || !slices.Equal(nodes, want) {
		t.Fatalf("root Search() = (%#v, %d), want (%#v, 3)", nodes, total, want)
	}

	// Verify every search result resolves directly through op.Get with matching metadata.
	wantIDs := []string{"40", "41", "30"}
	for i, node := range nodes {
		obj, err := op.Get(ctx, d, path.Join(node.Parent, node.Name))
		if err != nil {
			t.Fatalf("op.Get(%q) error = %v", path.Join(node.Parent, node.Name), err)
		}
		if obj.GetID() != wantIDs[i] || obj.GetSize() != node.Size || obj.IsDir() != node.IsDir {
			t.Fatalf("listing object = %#v, search node = %#v", obj, node)
		}
	}

	// Subdirectory search should scope directly to the resolved folder without fetching Views.
	args.Parent = seasonPath
	args.Scope = 2
	nodes, total, err = d.Search(ctx, args)
	if err != nil {
		t.Fatalf("subdirectory Search() error = %v", err)
	}
	if total != 2 || !slices.Equal(nodes, want[:2]) {
		t.Fatalf("subdirectory Search() = (%#v, %d), want (%#v, 2)", nodes, total, want[:2])
	}

	// Searching inside a file path should fail with errs.NotFolder.
	args.Parent = path.Join(seasonPath, nodes[0].Name)
	if _, _, err = d.Search(ctx, args); !errors.Is(err, errs.NotFolder) {
		t.Fatalf("file-scoped Search() error = %v, want NotFolder", err)
	}

	// Both sibling episodes share ParentID=30, so /Ancestors should be called only once.
	if calls := ancestorCalls.Load(); calls != 1 {
		t.Fatalf("ancestor requests = %d, want 1", calls)
	}
}

func TestSearchEmbyResume(t *testing.T) {
	lastPlayed := embyUserData{LastPlayedDate: "2026-09-13T10:28:06Z"}
	items := []embyItem{
		{ID: "40", Name: "Anime S01E03 Part A.mkv", Size: 7, UserData: lastPlayed},
		{ID: "41", Name: "Anime S01E04.mkv", UserData: lastPlayed},
		{ID: "42", Name: "Anime S01E03 Part B.mkv", Size: 8, UserData: lastPlayed},
		{ID: "43", Name: "Anime S01E03", IsFolder: true, UserData: lastPlayed},
	}

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/Users/test-user/Items" && r.URL.Query().Get("Ids") == "40,41,42" {
			_, _ = w.Write([]byte(`{"Items":[{"Id":"42","MediaSources":[{"Container":"mkv"}]},{"Id":"41","MediaSources":[{"Container":"mkv"}]},{"Id":"40","MediaSources":[{"Container":"mkv"}]}]}`))
			return
		}
		if r.URL.Path != "/Users/test-user/Items/Resume" || r.URL.Query().Get("ParentId") != "library" {
			t.Errorf("unexpected resume request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(listResp{
			Items:            items,
			TotalRecordCount: intPointer(len(items)),
		})
	}))
	defer server.Close()

	d := newTestEmby(server)
	d.RootFolderID = "library"

	args := driver.DriverSearchArgs{
		Parent:   "/" + embyResumeFolderName,
		Keywords: " aNiMe \t s01e03 ",
		Scope:    1,
		Page:     2,
		PerPage:  1,
	}
	nodes, total, err := d.Search(context.Background(), args)
	if err != nil {
		t.Fatalf("resume dir-only Search() error = %v", err)
	}
	if total != 0 || len(nodes) != 0 || calls.Load() != 1 {
		t.Fatalf("resume dir-only Search() = (%#v, %d, calls=%d), want empty after checking resume folders", nodes, total, calls.Load())
	}

	for _, scope := range []int{0, 2} {
		args.Scope = scope
		nodes, total, err := d.Search(context.Background(), args)
		if err != nil {
			t.Fatalf("resume Search(scope=%d) error = %v", scope, err)
		}
		if total != 2 || len(nodes) != 1 {
			t.Fatalf("resume Search(scope=%d) got %d nodes (total=%d), want 1 node (total=2)", scope, len(nodes), total)
		}
		got := nodes[0]
		if got.Parent != args.Parent || got.Size != 8 || got.IsDir || !strings.Contains(got.Name, "[S01E03] (ID42).mkv") {
			t.Fatalf("resume Search(scope=%d) node = %#v", scope, got)
		}
	}
}

func TestSearchEmbyTotalRecordCount(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		page      int
		wantErr   bool
		wantLen   int
		wantTotal int64
	}{
		{
			name:    "missing total",
			body:    `{"Items":[]}`,
			page:    1,
			wantErr: true,
		},
		{
			name:    "negative total",
			body:    `{"Items":[],"TotalRecordCount":-1}`,
			page:    1,
			wantErr: true,
		},
		{
			name:      "partial page is accepted",
			body:      `{"Items":[{"Id":"2","ParentId":"root","Name":"Movie.mp4"}],"TotalRecordCount":4}`,
			page:      1,
			wantLen:   1,
			wantTotal: 4,
		},
		{
			name:      "past the end",
			body:      `{"Items":[],"TotalRecordCount":1}`,
			page:      2,
			wantLen:   0,
			wantTotal: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			d := newTestEmby(server)
			d.RootFolderID = "root"

			nodes, total, err := d.Search(context.Background(), driver.DriverSearchArgs{
				Parent:  "/",
				Page:    tt.page,
				PerPage: 2,
			})
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Search() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if len(nodes) != tt.wantLen || total != tt.wantTotal {
				t.Fatalf("Search() = (%d nodes, total=%d), want (%d nodes, total=%d)", len(nodes), total, tt.wantLen, tt.wantTotal)
			}
		})
	}
}

func TestSearchEmbyFlattenedCollectionAndNestedSeries(t *testing.T) {
	view := embyItem{ID: "297035", Name: "剧集", Type: "CollectionFolder", IsFolder: true}
	// Internal physical library roots flattened by Emby when listing CollectionFolder 297035.
	physRoot1 := embyItem{ID: "297039", Name: "剧集", Type: "Folder", IsFolder: true}
	physRoot2 := embyItem{ID: "297036", Name: "国产剧", Type: "Folder", IsFolder: true}

	// Nested series: 剧集(297035) -> 日韩剧集(420891) -> Q(436782) -> 请回答1988(431721) -> 第 1 季(431722) -> 手拉手(431723)
	region := embyItem{ID: "420891", ParentID: "297039", Name: "日韩剧集", Type: "Folder", IsFolder: true}
	letterQ := embyItem{ID: "436782", ParentID: "420891", Name: "Q", Type: "Folder", IsFolder: true}
	nestedSeries := embyItem{ID: "431721", ParentID: "297035", Name: "请回答1988", Type: "Series", IsFolder: true}
	season := embyItem{ID: "431722", ParentID: "431721", Name: "第 1 季", Type: "Season", IsFolder: true}
	episode := embyItem{
		ID:           "431723",
		ParentID:     "431722",
		Name:         "手拉手",
		Type:         "Episode",
		SeriesName:   "请回答1988",
		ParentIndex:  intPointer(1),
		IndexNumber:  intPointer(1),
		MediaSources: []embyMediaSource{{Container: "mp4"}},
	}
	// Direct child series under CollectionFolder 297035 (physRoot2 is flattened).
	directSeries := embyItem{ID: "586479", ParentID: "297035", Name: "A计划", Type: "Series", IsFolder: true}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/Users/test-user/Views":
			_ = json.NewEncoder(w).Encode(listResp{Items: []embyItem{view}, TotalRecordCount: intPointer(1)})
		case "/Users/test-user/Items":
			if q.Has("SearchTerm") {
				switch q.Get("SearchTerm") {
				case "请回答":
					// Episode comes BEFORE series to test recursive series ancestor recovery!
					items := []embyItem{episode, nestedSeries, directSeries, physRoot1}
					_ = json.NewEncoder(w).Encode(listResp{Items: items, TotalRecordCount: intPointer(len(items))})
				default:
					items := []embyItem{nestedSeries}
					_ = json.NewEncoder(w).Encode(listResp{Items: items, TotalRecordCount: intPointer(len(items))})
				}
				return
			}
			children := map[string][]embyItem{
				"297035": {region, directSeries}, // physRoot1 & physRoot2 are flattened!
				"420891": {letterQ},
				"436782": {nestedSeries},
				"431721": {season},
				"431722": {episode},
			}[q.Get("ParentId")]
			_ = json.NewEncoder(w).Encode(listResp{Items: children, TotalRecordCount: intPointer(len(children))})
		case "/Items/431723/Ancestors":
			// Emby omits physical folders above Series on Episode /Ancestors!
			_ = json.NewEncoder(w).Encode([]embyItem{season, nestedSeries, view})
		case "/Items/431721/Ancestors":
			_ = json.NewEncoder(w).Encode([]embyItem{letterQ, region, physRoot1, view})
		case "/Items/586479/Ancestors":
			_ = json.NewEncoder(w).Encode([]embyItem{physRoot2, view})
		case "/Items/297039/Ancestors":
			_ = json.NewEncoder(w).Encode([]embyItem{view})
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	d := newTestEmby(server)
	d.Status = op.WORK
	d.MountPath = "/emby-flattened-test"
	d.CacheExpiration = 30
	t.Cleanup(func() { op.Cache.DeleteDirectoryTree(d, "/") })

	ctx := context.WithValue(context.Background(), conf.SkipHookKey, struct{}{})

	// 1. Root search: nested episode, nested series (with virtual ParentId=297035),
	//    direct series, and un-browsable physical root (must be skipped).
	nodes, _, err := d.Search(ctx, driver.DriverSearchArgs{
		Parent:   "/",
		Keywords: "请回答",
		Page:     1,
		PerPage:  10,
	})
	if err != nil {
		t.Fatalf("root Search() error = %v", err)
	}
	wantNestedParent := "/剧集 (ID297035)/日韩剧集 (ID420891)/Q (ID436782)"
	wantSeasonPath := wantNestedParent + "/请回答1988 (ID431721)/第 1 季 (ID431722)"
	want := []model.SearchNode{
		{Parent: wantSeasonPath, Name: "请回答1988 手拉手 - [S01E01] (ID431723).mp4"},
		{Parent: wantNestedParent, Name: "请回答1988 (ID431721)", IsDir: true},
		{Parent: "/剧集 (ID297035)", Name: "A计划 (ID586479)", IsDir: true},
	}
	if !slices.Equal(nodes, want) {
		t.Fatalf("root Search() nodes = %#v, want %#v", nodes, want)
	}
	for _, node := range nodes {
		full := path.Join(node.Parent, node.Name)
		if _, err := op.Get(ctx, d, full); err != nil {
			t.Fatalf("op.Get(%q) failed: %v", full, err)
		}
	}

	// 2. Searching directly inside top-level View /剧集 (ID297035) must also resolve nested series.
	nodes2, _, err := d.Search(ctx, driver.DriverSearchArgs{
		Parent:   "/剧集 (ID297035)",
		Keywords: "1988",
		Page:     1,
		PerPage:  10,
	})
	if err != nil {
		t.Fatalf("view Search() error = %v", err)
	}
	if !slices.Equal(nodes2, []model.SearchNode{{Parent: wantNestedParent, Name: "请回答1988 (ID431721)", IsDir: true}}) {
		t.Fatalf("view Search() nodes = %#v", nodes2)
	}
}
