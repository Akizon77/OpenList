package search

import (
	"context"
	"errors"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/search/searcher"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

type memorySearcher struct {
	mu         sync.Mutex
	autoUpdate bool
	nodes      []model.SearchNode
}

func (m *memorySearcher) Config() searcher.Config {
	return searcher.Config{Name: "memory", AutoUpdate: m.autoUpdate}
}

func (m *memorySearcher) Search(context.Context, model.SearchReq) ([]model.SearchNode, int64, error) {
	return nil, 0, nil
}

func (m *memorySearcher) Index(_ context.Context, node model.SearchNode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodes = append(m.nodes, node)
	return nil
}

func (m *memorySearcher) BatchIndex(_ context.Context, nodes []model.SearchNode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodes = append(m.nodes, nodes...)
	return nil
}

func (m *memorySearcher) Get(_ context.Context, parent string) ([]model.SearchNode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	parent = utils.FixAndCleanPath(parent)
	var out []model.SearchNode
	for _, n := range m.nodes {
		if n.Parent == parent {
			out = append(out, n)
		}
	}
	return out, nil
}

func (m *memorySearcher) Del(_ context.Context, prefix string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix = utils.FixAndCleanPath(prefix)
	dir, name := path.Dir(prefix), path.Base(prefix)
	kept := m.nodes[:0]
	for _, n := range m.nodes {
		if prefix == "/" {
			continue
		}
		if n.Parent == prefix || strings.HasPrefix(n.Parent, prefix+"/") {
			continue
		}
		if n.Parent == dir && n.Name == name {
			continue
		}
		kept = append(kept, n)
	}
	m.nodes = kept
	return nil
}

func (m *memorySearcher) Release(context.Context) error { return nil }

func (m *memorySearcher) Clear(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodes = nil
	return nil
}

func (m *memorySearcher) Count(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return int64(len(m.nodes)), nil
}

func (m *memorySearcher) CountByPrefix(_ context.Context, prefix string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix = utils.FixAndCleanPath(prefix)
	if prefix == "/" {
		return int64(len(m.nodes)), nil
	}
	dir, name := path.Dir(prefix), path.Base(prefix)
	var count int64
	for _, n := range m.nodes {
		if n.Parent == prefix || strings.HasPrefix(n.Parent, prefix+"/") || (n.Parent == dir && n.Name == name) {
			count++
		}
	}
	return count, nil
}

func (m *memorySearcher) hasPath(fullPath string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	fullPath = utils.FixAndCleanPath(fullPath)
	dir, name := path.Dir(fullPath), path.Base(fullPath)
	for _, n := range m.nodes {
		if n.Parent == dir && n.Name == name {
			return true
		}
	}
	return false
}

type mockStorage struct {
	model.Storage
	driverName string
	dirs       map[string][]model.Obj
	dirErrs    map[string]error
	onList     func(dirPath string)
}

func (s *mockStorage) Config() driver.Config {
	return driver.Config{Name: s.driverName, NoCache: true}
}
func (s *mockStorage) GetAddition() driver.Additional { return nil }
func (s *mockStorage) Init(context.Context) error     { return nil }
func (s *mockStorage) Drop(context.Context) error     { return nil }
func (s *mockStorage) GetRoot(context.Context) (model.Obj, error) {
	return &model.Object{Name: "root", Path: "/", IsFolder: true}, nil
}
func (s *mockStorage) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	return nil, nil
}
func (s *mockStorage) List(_ context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	p := utils.FixAndCleanPath(dir.GetPath())
	if s.onList != nil {
		s.onList(p)
	}
	if err, ok := s.dirErrs[p]; ok {
		return nil, err
	}
	return s.dirs[p], nil
}

func setupSearchTest(t *testing.T, s searcher.Searcher) {
	t.Helper()
	prevConf := conf.Conf
	prevInstance := instance
	database, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conf.Conf = conf.DefaultConfig(t.TempDir())
	db.Init(database)
	instance = s
	t.Cleanup(func() {
		instance = prevInstance
		conf.Conf = prevConf
		op.Cache.ClearAll()
	})
}

func mockDir(fullPath string) *model.Object {
	return &model.Object{Name: path.Base(fullPath), Path: fullPath, IsFolder: true}
}

func mockFile(fullPath string, size int64) *model.Object {
	return &model.Object{Name: path.Base(fullPath), Path: fullPath, Size: size}
}

func TestBuildFullIndexContinuesAcrossFailedStorageAndPreservesOldData(t *testing.T) {
	mem := &memorySearcher{
		autoUpdate: true,
		nodes: []model.SearchNode{
			{Parent: "/", Name: "broken", IsDir: true},
			{Parent: "/broken", Name: "old.mp4", Size: 100},
		},
	}
	setupSearchTest(t, mem)

	healthy := &mockStorage{
		Storage:    model.Storage{MountPath: "/healthy", Status: op.WORK},
		driverName: "Mock",
		dirs: map[string][]model.Obj{
			"/": {mockFile("/a.mp4", 10), mockFile("/b.mp4", 20)},
		},
	}
	broken := &mockStorage{
		Storage:    model.Storage{MountPath: "/broken", Status: op.WORK},
		driverName: "Mock",
		dirErrs:    map[string]error{"/": errors.New("storage offline")},
	}
	other := &mockStorage{
		Storage:    model.Storage{MountPath: "/other", Status: op.WORK},
		driverName: "Mock",
		dirs: map[string][]model.Obj{
			"/": {mockFile("/c.mp4", 30)},
		},
	}

	prevTime := time.Date(2026, time.November, 1, 10, 0, 0, 0, time.UTC)
	prev := &model.IndexProgress{
		ObjCount:     2,
		LastDoneTime: &prevTime,
		Storages: []model.StorageIndexStatus{
			{MountPath: "/broken", Driver: "Mock", ObjCount: 2, UpdatedAt: &prevTime},
		},
	}

	var stopped atomic.Bool
	if err := buildFullIndex(context.Background(), []driver.Driver{healthy, broken, other}, prev, nil, 10, &stopped); err != nil {
		t.Fatalf("buildFullIndex() error = %v, want nil on partial success", err)
	}

	for _, wantPath := range []string{"/healthy/a.mp4", "/healthy/b.mp4", "/other/c.mp4", "/broken/old.mp4"} {
		if !mem.hasPath(wantPath) {
			t.Errorf("expected %q to remain or be indexed, nodes = %#v", wantPath, mem.nodes)
		}
	}

	progress, err := Progress()
	if err != nil {
		t.Fatalf("Progress() error = %v", err)
	}
	if progress.Status != model.IndexStatusPartial || !progress.IsDone {
		t.Fatalf("status = %q is_done = %v, want partial/true", progress.Status, progress.IsDone)
	}
	if progress.LastDoneTime == nil || !progress.LastDoneTime.After(prevTime) {
		t.Fatalf("LastDoneTime = %v, want updated after %v", progress.LastDoneTime, prevTime)
	}
	if progress.TotalStorages != 3 || progress.DoneStorages != 2 || progress.FailedStorages != 1 {
		t.Fatalf("storages summary = total:%d done:%d failed:%d", progress.TotalStorages, progress.DoneStorages, progress.FailedStorages)
	}
	if progress.ErrorCount != 1 || len(progress.Errors) != 1 || progress.Errors[0].Path != "/broken" {
		t.Fatalf("errors = count:%d items:%#v", progress.ErrorCount, progress.Errors)
	}

	byMount := map[string]model.StorageIndexStatus{}
	for _, s := range progress.Storages {
		byMount[s.MountPath] = s
	}
	if byMount["/healthy"].Status != model.IndexStatusDone || byMount["/healthy"].UpdatedAt == nil {
		t.Fatalf("/healthy status = %#v", byMount["/healthy"])
	}
	if byMount["/broken"].Status != model.IndexStatusFailed || byMount["/broken"].UpdatedAt == nil || !byMount["/broken"].UpdatedAt.Equal(prevTime) {
		t.Fatalf("/broken should keep previous UpdatedAt: %#v", byMount["/broken"])
	}
	if byMount["/other"].Status != model.IndexStatusDone || byMount["/other"].UpdatedAt == nil {
		t.Fatalf("/other status = %#v", byMount["/other"])
	}
}

func TestBuildFullIndexSkipsFailedSubdirAndUpdatesHealthySiblings(t *testing.T) {
	mem := &memorySearcher{
		autoUpdate: true,
		nodes: []model.SearchNode{
			{Parent: "/", Name: "media", IsDir: true},
			{Parent: "/media", Name: "good", IsDir: true},
			{Parent: "/media/good", Name: "removed.mp4", Size: 10},
			{Parent: "/media", Name: "bad", IsDir: true},
			{Parent: "/media/bad", Name: "keep.mp4", Size: 20},
		},
	}
	setupSearchTest(t, mem)

	media := &mockStorage{
		Storage:    model.Storage{MountPath: "/media", Status: op.WORK},
		driverName: "Emby",
		dirs: map[string][]model.Obj{
			"/":          {mockDir("/good"), mockDir("/bad"), mockDir("/also-good")},
			"/good":      {mockFile("/good/new.mp4", 50)},
			"/also-good": {mockFile("/also-good/ok.mp4", 60)},
		},
		dirErrs: map[string]error{
			"/bad": errors.New("upstream 502"),
		},
	}

	var stopped atomic.Bool
	if err := buildFullIndex(context.Background(), []driver.Driver{media}, &model.IndexProgress{ObjCount: 5}, nil, 10, &stopped); err != nil {
		t.Fatalf("buildFullIndex() error = %v", err)
	}

	if !mem.hasPath("/media/good/new.mp4") || mem.hasPath("/media/good/removed.mp4") {
		t.Fatalf("/media/good was not synced properly: %#v", mem.nodes)
	}
	if !mem.hasPath("/media/also-good/ok.mp4") {
		t.Fatalf("sibling /media/also-good was skipped after /media/bad error: %#v", mem.nodes)
	}
	if !mem.hasPath("/media/bad/keep.mp4") {
		t.Fatalf("failed directory /media/bad lost its previous index: %#v", mem.nodes)
	}

	progress, err := Progress()
	if err != nil {
		t.Fatalf("Progress() error = %v", err)
	}
	if progress.Status != model.IndexStatusPartial || progress.LastDoneTime == nil {
		t.Fatalf("progress = status:%q lastDone:%v", progress.Status, progress.LastDoneTime)
	}
	if len(progress.Storages) != 1 || progress.Storages[0].Status != model.IndexStatusPartial || progress.Storages[0].UpdatedAt == nil {
		t.Fatalf("storage status = %#v", progress.Storages)
	}
	if len(progress.Errors) != 1 || progress.Errors[0].Path != "/media/bad" {
		t.Fatalf("recorded errors = %#v", progress.Errors)
	}
}

func TestBuildFullIndexAllStoragesFailedPreservesPreviousTimestamp(t *testing.T) {
	mem := &memorySearcher{
		autoUpdate: true,
		nodes: []model.SearchNode{
			{Parent: "/", Name: "broken", IsDir: true},
			{Parent: "/broken", Name: "keep.mp4", Size: 10},
		},
	}
	setupSearchTest(t, mem)

	broken := &mockStorage{
		Storage:    model.Storage{MountPath: "/broken", Status: op.WORK},
		driverName: "Mock",
		dirErrs:    map[string]error{"/": errors.New("timeout")},
	}
	lastDone := time.Date(2026, time.November, 1, 12, 0, 0, 0, time.UTC)
	prev := &model.IndexProgress{ObjCount: 2, LastDoneTime: &lastDone}

	var stopped atomic.Bool
	err := buildFullIndex(context.Background(), []driver.Driver{broken}, prev, nil, 10, &stopped)
	if err == nil {
		t.Fatal("buildFullIndex() error = nil, want failure when nothing could be updated")
	}
	if !mem.hasPath("/broken/keep.mp4") {
		t.Fatal("existing index was not preserved on failure")
	}

	progress, err := Progress()
	if err != nil {
		t.Fatalf("Progress() error = %v", err)
	}
	if progress.Status != model.IndexStatusFailed {
		t.Fatalf("status = %q, want failed", progress.Status)
	}
	if progress.LastDoneTime == nil || !progress.LastDoneTime.Equal(lastDone) {
		t.Fatalf("LastDoneTime = %v, want preserved %v", progress.LastDoneTime, lastDone)
	}
	if progress.LastAttemptTime == nil || !progress.LastAttemptTime.After(lastDone) {
		t.Fatalf("LastAttemptTime = %v, want updated", progress.LastAttemptTime)
	}
}

func TestBuildFullIndexStopPreservesCommittedAndUnscannedStorages(t *testing.T) {
	mem := &memorySearcher{
		autoUpdate: true,
		nodes: []model.SearchNode{
			{Parent: "/", Name: "second", IsDir: true},
			{Parent: "/second", Name: "existing.mp4", Size: 10},
		},
	}
	setupSearchTest(t, mem)

	var stopped atomic.Bool
	first := &mockStorage{
		Storage:    model.Storage{MountPath: "/first", Status: op.WORK},
		driverName: "Mock",
		dirs:       map[string][]model.Obj{"/": {mockFile("/one.mp4", 10)}},
	}
	second := &mockStorage{
		Storage:    model.Storage{MountPath: "/second", Status: op.WORK},
		driverName: "Mock",
		dirs:       map[string][]model.Obj{"/": {mockFile("/two.mp4", 20)}},
		onList: func(string) {
			stopped.Store(true)
		},
	}

	err := buildFullIndex(context.Background(), []driver.Driver{first, second}, &model.IndexProgress{ObjCount: 2}, nil, 10, &stopped)
	if !errors.Is(err, errBuildIndexStopped) {
		t.Fatalf("buildFullIndex() error = %v, want errBuildIndexStopped", err)
	}
	if !mem.hasPath("/first/one.mp4") {
		t.Fatal("first storage should remain committed after stop")
	}
	if !mem.hasPath("/second/existing.mp4") {
		t.Fatal("second storage old index should be preserved after stop")
	}
	progress, err := Progress()
	if err != nil {
		t.Fatalf("Progress() error = %v", err)
	}
	if progress.Status != model.IndexStatusStopped || progress.LastDoneTime == nil {
		t.Fatalf("progress = status:%q lastDone:%v", progress.Status, progress.LastDoneTime)
	}
}

func TestNormalizeIndexProgressMigratesLegacyAndInterruptedState(t *testing.T) {
	legacyFailureTime := time.Date(2026, time.September, 8, 14, 24, 31, 0, time.Local)
	legacy := &model.IndexProgress{
		IsDone:       true,
		LastDoneTime: &legacyFailureTime,
		Error:        "legacy failure",
	}
	normalizeIndexProgress(legacy)
	if legacy.LastDoneTime != nil || legacy.LastAttemptTime == nil || !legacy.LastAttemptTime.Equal(legacyFailureTime) {
		t.Fatalf("legacy normalized = %#v", legacy)
	}
	if legacy.Status != model.IndexStatusFailed {
		t.Fatalf("legacy status = %q, want failed", legacy.Status)
	}

	interrupted := &model.IndexProgress{
		IsDone:         false,
		Status:         model.IndexStatusScanning,
		CurrentStorage: "/media",
		CurrentPath:    "/media/movies",
	}
	normalizeIndexProgress(interrupted)
	if !interrupted.IsDone || interrupted.Status != model.IndexStatusStopped || interrupted.CurrentPath != "" {
		t.Fatalf("interrupted normalized = %#v", interrupted)
	}
}

func TestRecordAutoUpdateRefreshesTimestampAndCounts(t *testing.T) {
	mem := &memorySearcher{
		autoUpdate: true,
		nodes: []model.SearchNode{
			{Parent: "/", Name: "media", IsDir: true},
			{Parent: "/media", Name: "a.mp4", Size: 1},
			{Parent: "/media", Name: "b.mp4", Size: 2},
		},
	}
	setupSearchTest(t, mem)

	oldTime := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)
	WriteProgress(&model.IndexProgress{
		ObjCount:     2,
		IsDone:       true,
		Status:       model.IndexStatusDone,
		LastDoneTime: &oldTime,
		Storages: []model.StorageIndexStatus{
			{MountPath: "/media", Driver: "Mock", Status: model.IndexStatusDone, ObjCount: 2, UpdatedAt: &oldTime},
		},
	})

	recordAutoUpdate(context.Background(), "/media/movies", 1, 0)

	progress, err := Progress()
	if err != nil {
		t.Fatalf("Progress() error = %v", err)
	}
	if progress.ObjCount != 3 {
		t.Fatalf("ObjCount = %d, want 3", progress.ObjCount)
	}
	if progress.LastDoneTime == nil || !progress.LastDoneTime.After(oldTime) {
		t.Fatalf("LastDoneTime = %v, want after %v", progress.LastDoneTime, oldTime)
	}
	if progress.Storages[0].ObjCount != 3 || progress.Storages[0].UpdatedAt == nil || !progress.Storages[0].UpdatedAt.After(oldTime) {
		t.Fatalf("storage progress not refreshed: %#v", progress.Storages[0])
	}
}

func TestBuildFullIndexBleveFallbackBehavior(t *testing.T) {
	// 1. Existing non-empty Bleve index is preserved when any storage fails.
	bleveWithData := &memorySearcher{
		autoUpdate: false,
		nodes:      []model.SearchNode{{Parent: "/ok", Name: "old.mp4", Size: 10}},
	}
	setupSearchTest(t, bleveWithData)

	okStorage := &mockStorage{
		Storage:    model.Storage{MountPath: "/ok", Status: op.WORK},
		driverName: "Mock",
		dirs:       map[string][]model.Obj{"/": {mockFile("/new.mp4", 20)}},
	}
	badStorage := &mockStorage{
		Storage:    model.Storage{MountPath: "/bad", Status: op.WORK},
		driverName: "Mock",
		dirErrs:    map[string]error{"/": errors.New("offline")},
	}

	var stopped atomic.Bool
	err := buildFullIndex(context.Background(), []driver.Driver{okStorage, badStorage}, &model.IndexProgress{ObjCount: 1}, nil, 10, &stopped)
	if err == nil {
		t.Fatal("expected error when non-incremental searcher preserves existing index")
	}
	if !bleveWithData.hasPath("/ok/old.mp4") || bleveWithData.hasPath("/ok/new.mp4") {
		t.Fatalf("existing Bleve index should be preserved, nodes = %#v", bleveWithData.nodes)
	}

	// 2. Empty initial Bleve index commits succeeded storages instead of staying empty.
	emptyBleve := &memorySearcher{autoUpdate: false}
	setupSearchTest(t, emptyBleve)
	if err := buildFullIndex(context.Background(), []driver.Driver{okStorage, badStorage}, &model.IndexProgress{}, nil, 10, &stopped); err != nil {
		t.Fatalf("empty Bleve partial build error = %v", err)
	}
	if !emptyBleve.hasPath("/ok/new.mp4") {
		t.Fatalf("empty Bleve should index succeeded storage, nodes = %#v", emptyBleve.nodes)
	}
}

func TestValidateIndexRequestRateLimit(t *testing.T) {
	for _, value := range []string{"0", "0.5", "10"} {
		if err := validateIndexRequestRateLimit(value); err != nil {
			t.Errorf("validateIndexRequestRateLimit(%q) error = %v", value, err)
		}
	}
	for _, value := range []string{"", "-1", "NaN", "+Inf", "invalid"} {
		if err := validateIndexRequestRateLimit(value); err == nil {
			t.Errorf("validateIndexRequestRateLimit(%q) error = nil", value)
		}
	}
}

func TestLockUpdateSerializesSameParent(t *testing.T) {
	unlockFirst := lockUpdate("/same-parent")
	secondStarted := make(chan struct{})
	secondAcquired := make(chan struct{})
	secondReleased := make(chan struct{})
	go func() {
		close(secondStarted)
		unlockSecond := lockUpdate("/same-parent")
		close(secondAcquired)
		unlockSecond()
		close(secondReleased)
	}()
	<-secondStarted

	select {
	case <-secondAcquired:
		t.Fatal("second update acquired the same parent lock")
	case <-time.After(20 * time.Millisecond):
	}

	unlockFirst()
	select {
	case <-secondReleased:
	case <-time.After(time.Second):
		t.Fatal("second update did not acquire the released parent lock")
	}

	updateLocksMu.Lock()
	defer updateLocksMu.Unlock()
	if len(updateLocks) != 0 {
		t.Fatalf("update locks were not cleaned up: %d", len(updateLocks))
	}
}

func TestLockUpdateAllowsDifferentParents(t *testing.T) {
	unlockFirst := lockUpdate("/first-parent")
	defer unlockFirst()

	secondAcquired := make(chan struct{})
	go func() {
		unlockSecond := lockUpdate("/second-parent")
		unlockSecond()
		close(secondAcquired)
	}()

	select {
	case <-secondAcquired:
	case <-time.After(time.Second):
		t.Fatal("update for a different parent was blocked")
	}
}

type mockNativeSearchStorage struct {
	mockStorage
}

func (s *mockNativeSearchStorage) Search(context.Context, driver.DriverSearchArgs) ([]model.SearchNode, int64, error) {
	return nil, 0, nil
}

func TestPlanFullIndexStoragesMarksSkipReasonAndNativeSearch(t *testing.T) {
	emby := &mockNativeSearchStorage{
		mockStorage: mockStorage{
			Storage:    model.Storage{MountPath: "/emby", Status: op.WORK, DisableIndex: true},
			driverName: "Emby",
		},
	}
	ignored := &mockStorage{
		Storage:    model.Storage{MountPath: "/temp", Status: op.WORK},
		driverName: "Local",
	}
	normal := &mockStorage{
		Storage:    model.Storage{MountPath: "/media", Status: op.WORK},
		driverName: "Local",
	}

	_, statuses, _, _ := planFullIndexStorages([]driver.Driver{emby, ignored, normal}, nil, []string{"/temp"})
	byMount := map[string]model.StorageIndexStatus{}
	for _, s := range statuses {
		byMount[s.MountPath] = s
	}

	if !byMount["/emby"].NativeSearch || byMount["/emby"].Status != model.IndexStatusSkipped || byMount["/emby"].SkipReason != "disabled" {
		t.Fatalf("/emby status = %#v, want skipped/disabled + native_search", byMount["/emby"])
	}
	if byMount["/temp"].Status != model.IndexStatusSkipped || byMount["/temp"].SkipReason != "ignored" {
		t.Fatalf("/temp status = %#v, want skipped/ignored", byMount["/temp"])
	}
	if byMount["/media"].NativeSearch || byMount["/media"].Status != model.IndexStatusPending || byMount["/media"].SkipReason != "" {
		t.Fatalf("/media status = %#v, want pending without skip_reason", byMount["/media"])
	}
}

func TestStartBuildIndexExposesRunningProgressImmediately(t *testing.T) {
	mem := &memorySearcher{autoUpdate: true}
	setupSearchTest(t, mem)

	if err := db.CreateUser(&model.User{Username: "admin", Role: model.ADMIN}); err != nil {
		t.Fatalf("CreateUser(admin) error = %v", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	driverName := t.Name()
	op.RegisterDriver(func() driver.Driver {
		return &nativeSearchStub{
			mockStorage: mockStorage{
				driverName: driverName,
				dirs:       map[string][]model.Obj{"/": {mockFile("/a.mp4", 10)}},
				onList: func(string) {
					select {
					case <-entered:
					default:
						close(entered)
					}
					<-release
				},
			},
		}
	})
	id, err := op.CreateStorage(context.Background(), model.Storage{
		MountPath: "/slow",
		Driver:    driverName,
		Addition:  "{}",
	})
	if err != nil {
		t.Fatalf("CreateStorage error = %v", err)
	}
	t.Cleanup(func() {
		_ = op.DeleteStorageById(context.Background(), id)
	})

	if err := StartBuildIndex(context.Background(), []string{"/"}, nil, 10, true); err != nil {
		t.Fatalf("StartBuildIndex() error = %v", err)
	}
	if err := StartBuildIndex(context.Background(), []string{"/"}, nil, 10, true); !errors.Is(err, errs.BuildIndexIsRunning) {
		t.Fatalf("second StartBuildIndex() error = %v, want BuildIndexIsRunning", err)
	}

	progress, err := Progress()
	if err != nil {
		t.Fatalf("Progress() error = %v", err)
	}
	if progress.IsDone || progress.Status != model.IndexStatusScanning || !progress.SupportsUpdate {
		t.Fatalf("immediate progress = %#v, want running scanning with supports_update", progress)
	}

	<-entered
	live, err := Progress()
	if err != nil {
		t.Fatalf("live Progress() error = %v", err)
	}
	if live.CurrentPath != "/slow" || live.ScannedDirs < 1 {
		t.Fatalf("live progress = path:%q dirs:%d, want /slow and >=1", live.CurrentPath, live.ScannedDirs)
	}

	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !Running() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if Running() {
		t.Fatal("index build did not finish in time")
	}

	done, err := Progress()
	if err != nil {
		t.Fatalf("final Progress() error = %v", err)
	}
	if !done.IsDone || done.Status != model.IndexStatusDone || done.ObjCount < 1 {
		t.Fatalf("final progress = %#v, want done with indexed objects", done)
	}
}
