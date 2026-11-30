package search

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

type nativeSearchStub struct {
	mockStorage
	search func(context.Context, driver.DriverSearchArgs) ([]model.SearchNode, int64, error)
}

func (*nativeSearchStub) GetAddition() driver.Additional { return &struct{}{} }

func (s *nativeSearchStub) Search(ctx context.Context, args driver.DriverSearchArgs) ([]model.SearchNode, int64, error) {
	return s.search(ctx, args)
}

func createNativeSearchMount(t *testing.T, run func(context.Context, driver.DriverSearchArgs) ([]model.SearchNode, int64, error)) {
	t.Helper()
	name := t.Name()
	op.RegisterDriver(func() driver.Driver {
		return &nativeSearchStub{
			mockStorage: mockStorage{driverName: name},
			search:      run,
		}
	})
	id, err := op.CreateStorage(context.Background(), model.Storage{
		MountPath:    "/emby",
		Driver:       name,
		Addition:     "{}",
		DisableIndex: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.DeleteStorageById(context.Background(), id); err != nil {
			t.Error(err)
		}
	})
}

type localSearchStub struct {
	filteredSearchStub
	search func(context.Context, model.SearchReq) ([]model.SearchNode, int64, error)
}

func (s *localSearchStub) Search(ctx context.Context, req model.SearchReq) ([]model.SearchNode, int64, error) {
	if s.search != nil {
		return s.search(ctx, req)
	}
	var matched []model.SearchNode
	for _, node := range s.nodes {
		if utils.IsSubPath(req.Parent, node.Parent) && matchesScope(req.Scope, node.IsDir) {
			matched = append(matched, node)
		}
	}
	from := (req.Page - 1) * req.PerPage
	if from >= len(matched) {
		return nil, int64(len(matched)), nil
	}
	return matched[from:min(from+req.PerPage, len(matched))], int64(len(matched)), nil
}

func TestSearchFilteredMergesNativeWithIndex(t *testing.T) {
	for _, parent := range []string{"/emby", "/"} {
		t.Run(parent, func(t *testing.T) {
			nativeNodes := []model.SearchNode{
				{Parent: "/locked", Name: "native-private.mkv"},
				{Parent: "/", Name: "shared.mkv", Size: 20},
				{Parent: "/series", Name: "episode.mkv", Size: 30},
				{Parent: "/series", Name: "shared.mkv", Size: 40},
			}
			localNodes := []model.SearchNode{
				{Parent: "/emby", Name: "shared.mkv", Size: 10},
				{Parent: "/emby/series", Name: "local.srt"},
				{Parent: "/emby/locked", Name: "index-private.mkv"},
				{Parent: "/other", Name: "indexed-only.mp4"},
			}
			setupSearchTest(t, &localSearchStub{filteredSearchStub: filteredSearchStub{nodes: localNodes}})
			createNativeSearchMount(t, func(_ context.Context, args driver.DriverSearchArgs) ([]model.SearchNode, int64, error) {
				if args.Parent != "/" || args.Keywords != "episode" || args.Scope != 2 {
					return nil, 0, fmt.Errorf("unexpected driver args: %+v", args)
				}
				from := (args.Page - 1) * args.PerPage
				if from >= len(nativeNodes) {
					return nil, int64(len(nativeNodes)), nil
				}
				return nativeNodes[from:min(from+args.PerPage, len(nativeNodes))], int64(len(nativeNodes)), nil
			})

			want := []model.SearchNode{
				{Parent: "/emby", Name: "shared.mkv", Size: 20},
				{Parent: "/emby/series", Name: "episode.mkv", Size: 30},
				{Parent: "/emby/series", Name: "shared.mkv", Size: 40},
				{Parent: "/emby/series", Name: "local.srt"},
			}
			if parent == "/" {
				want = append(want, model.SearchNode{Parent: "/other", Name: "indexed-only.mp4"})
			}

			for page := 1; page <= 3; page++ {
				checked := make(map[string]bool)
				req := model.SearchReq{
					Parent:   parent,
					Keywords: "episode",
					Scope:    2,
					PageReq:  model.PageReq{Page: page, PerPage: 3},
				}
				nodes, total, err := SearchFiltered(context.Background(), req, func(node model.SearchNode) bool {
					checked[path.Join(node.Parent, node.Name)] = true
					return node.Parent != "/emby/locked"
				})
				if err != nil {
					t.Fatalf("page %d error = %v", page, err)
				}
				wantPage := want[min((page-1)*3, len(want)):min(page*3, len(want))]
				if total != int64(len(want)) {
					t.Fatalf("page %d total = %d, want %d", page, total, len(want))
				}
				if !slices.Equal(nodes, wantPage) {
					t.Fatalf("page %d nodes = %#v, want %#v", page, nodes, wantPage)
				}
				if !checked["/emby/locked/native-private.mkv"] || !checked["/emby/locked/index-private.mkv"] {
					t.Fatalf("page %d filter did not check both sources: %v", page, checked)
				}
			}
		})
	}
}

func TestSearchFilteredRunsSourcesConcurrently(t *testing.T) {
	nativeStarted := make(chan struct{})
	localStarted := make(chan struct{})

	setupSearchTest(t, &localSearchStub{
		search: func(ctx context.Context, _ model.SearchReq) ([]model.SearchNode, int64, error) {
			close(localStarted)
			select {
			case <-nativeStarted:
				return []model.SearchNode{{Parent: "/emby", Name: "local.srt"}}, 1, nil
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			}
		},
	})
	createNativeSearchMount(t, func(ctx context.Context, _ driver.DriverSearchArgs) ([]model.SearchNode, int64, error) {
		close(nativeStarted)
		select {
		case <-localStarted:
			return []model.SearchNode{{Parent: "/", Name: "movie.mkv"}}, 1, nil
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	nodes, total, err := SearchFiltered(ctx, model.SearchReq{
		Parent:  "/emby",
		PageReq: model.PageReq{Page: 1, PerPage: 10},
	}, nil)
	if err != nil {
		t.Fatalf("SearchFiltered() error = %v", err)
	}
	if total != 2 || len(nodes) != 2 {
		t.Fatalf("SearchFiltered() = (%#v, %d), want 2 hits", nodes, total)
	}
}

func TestSearchFilteredSourceFallback(t *testing.T) {
	nativeErr := errors.New("native unavailable")
	indexErr := errors.New("index unavailable")

	tests := []struct {
		name     string
		native   error
		local    error
		noIndex  bool
		wantSize int64
	}{
		{name: "local fallback when native fails", native: nativeErr, wantSize: 10},
		{name: "native fallback when local fails", local: indexErr, wantSize: 20},
		{name: "native only with search_index none", noIndex: true, wantSize: 20},
		{name: "error when both sources fail", native: nativeErr, local: indexErr},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.noIndex {
				setupSearchTest(t, nil)
				op.Cache.SetSetting(conf.SearchIndex, &model.SettingItem{Key: conf.SearchIndex, Value: "none"})
			} else {
				setupSearchTest(t, &localSearchStub{
					search: func(context.Context, model.SearchReq) ([]model.SearchNode, int64, error) {
						return []model.SearchNode{{Parent: "/emby", Name: "movie.mkv", Size: 10}}, 1, tt.local
					},
				})
			}

			if HasDriverSearcher() {
				t.Fatal("HasDriverSearcher() = true before creating native mount")
			}
			createNativeSearchMount(t, func(context.Context, driver.DriverSearchArgs) ([]model.SearchNode, int64, error) {
				return []model.SearchNode{{Parent: "/", Name: "movie.mkv", Size: 20}}, 1, tt.native
			})
			if !HasDriverSearcher() {
				t.Fatal("HasDriverSearcher() = false after creating working native mount")
			}

			req := model.SearchReq{
				Parent:  "/emby",
				PageReq: model.PageReq{Page: 1, PerPage: 10},
			}
			nodes, total, err := SearchFiltered(context.Background(), req, nil)
			if tt.wantSize == 0 {
				if !errors.Is(err, nativeErr) || !errors.Is(err, indexErr) {
					t.Fatalf("both-failed error = %v, want both native and index errors", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("SearchFiltered() error = %v", err)
			}
			if total != 1 || len(nodes) != 1 || nodes[0].Parent != "/emby" || nodes[0].Size != tt.wantSize {
				t.Fatalf("SearchFiltered() = (%#v, %d), want single hit with size %d", nodes, total, tt.wantSize)
			}

			if tt.noIndex {
				req.Parent = "/other"
				if _, _, err := SearchFiltered(context.Background(), req, nil); !errors.Is(err, errs.SearchNotAvailable) {
					t.Fatalf("unmatched mount without index: error = %v, want SearchNotAvailable", err)
				}
			}
		})
	}
}

func TestMatchDriverSearches(t *testing.T) {
	makeNative := func(mount, status string, disabled bool) *nativeSearchStub {
		return &nativeSearchStub{
			mockStorage: mockStorage{
				Storage: model.Storage{MountPath: mount, Status: status, Disabled: disabled},
			},
		}
	}

	replica := makeNative("/emby.balance1", op.WORK, false)
	nested := makeNative("/emby/shadowed/native", op.WORK, false)
	storages := []driver.Driver{
		replica,
		nested,
		makeNative("/emby.balance2", op.WORK, false),
		makeNative("/emby", "offline", false),
		makeNative("/disabled", op.WORK, true),
		&mockStorage{Storage: model.Storage{MountPath: "/emby/shadowed", Status: op.WORK}},
	}

	tests := []struct {
		parent string
		want   []driverSearchTarget
	}{
		{
			parent: "/",
			want: []driverSearchTarget{
				{mountPath: "/emby", parent: "/", searcher: replica},
				{mountPath: "/emby/shadowed/native", parent: "/", searcher: nested},
			},
		},
		{
			parent: "/emby/series",
			want: []driverSearchTarget{
				{mountPath: "/emby", parent: "/series", searcher: replica},
			},
		},
		{
			parent: "/emby/shadowed",
			want: []driverSearchTarget{
				{mountPath: "/emby/shadowed/native", parent: "/", searcher: nested},
			},
		},
		{parent: "/emby/shadowed/unrelated", want: nil},
		{parent: "/emby2", want: nil},
	}

	for _, tt := range tests {
		targets, _ := matchDriverSearches(storages, tt.parent)
		if !slices.Equal(targets, tt.want) {
			t.Errorf("matchDriverSearches(%q) = %+v, want %+v", tt.parent, targets, tt.want)
		}
	}
}

func TestSearchDriverPrefixPagination(t *testing.T) {
	t.Run("tracks unfetched hits", func(t *testing.T) {
		native := &nativeSearchStub{
			search: func(_ context.Context, args driver.DriverSearchArgs) ([]model.SearchNode, int64, error) {
				if args.Page != 1 || args.PerPage != 2 {
					return nil, 0, fmt.Errorf("unexpected args: %+v", args)
				}
				return []model.SearchNode{{Parent: "/", Name: "a"}, {Parent: "/", Name: "b"}}, 5, nil
			},
		}
		target := driverSearchTarget{mountPath: "/emby", parent: "/", searcher: native}
		mounts := map[string]struct{}{"/emby": {}}

		nodes, total, err := searchDriverPrefix(context.Background(), target, mounts, model.SearchReq{Parent: "/emby"}, 2, nil)
		if err != nil {
			t.Fatalf("searchDriverPrefix() error = %v", err)
		}
		if len(nodes) != 2 || total != 5 {
			t.Fatalf("searchDriverPrefix() = (%d nodes, total=%d), want (2, 5)", len(nodes), total)
		}
	})

	t.Run("stops on empty page", func(t *testing.T) {
		calls := 0
		native := &nativeSearchStub{
			search: func(context.Context, driver.DriverSearchArgs) ([]model.SearchNode, int64, error) {
				calls++
				return nil, 10, nil
			},
		}
		target := driverSearchTarget{mountPath: "/emby", parent: "/", searcher: native}
		mounts := map[string]struct{}{"/emby": {}}

		nodes, total, err := searchDriverPrefix(context.Background(), target, mounts, model.SearchReq{Parent: "/emby"}, 5, nil)
		if err != nil {
			t.Fatalf("searchDriverPrefix() error = %v", err)
		}
		if len(nodes) != 0 || total != 0 || calls != 1 {
			t.Fatalf("searchDriverPrefix() = (%d nodes, total=%d, calls=%d), want (0, 0, 1)", len(nodes), total, calls)
		}
	})
}

func TestRunSearchTasksTimesOutSlowSource(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	release := make(chan struct{})
	defer close(release)

	tasks := []searchTask{
		{
			name: "/emby",
			run: func(context.Context) ([]model.SearchNode, int64, error) {
				<-release // Simulate a source that ignores ctx cancellation.
				return nil, 0, nil
			},
		},
		{
			name:    "local index",
			isLocal: true,
			run: func(context.Context) ([]model.SearchNode, int64, error) {
				return []model.SearchNode{{Name: "hit"}}, 1, nil
			},
		},
	}

	results := runSearchTasks(ctx, tasks)
	if !errors.Is(results[0].err, context.DeadlineExceeded) {
		t.Fatalf("slow source err = %v, want DeadlineExceeded", results[0].err)
	}
	if results[1].err != nil || results[1].total != 1 {
		t.Fatalf("fast source result = %+v, want 1 hit without error", results[1])
	}
}
