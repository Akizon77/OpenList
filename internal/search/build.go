package search

import (
	"context"
	stderrors "errors"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	internalnet "github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/search/searcher"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	mapset "github.com/deckarep/golang-set/v2"
	log "github.com/sirupsen/logrus"
)

var (
	Quit                 = atomic.Pointer[chan struct{}]{}
	errBuildIndexStopped = stderrors.New("index build stopped")
)

func Running() bool {
	return Quit.Load() != nil
}

type storagePlan struct {
	mountPath     string
	driverName    string
	drivers       []driver.Driver
	skipped       bool
	hasChildMount bool
	prevObjCount  uint64
	prevUpdatedAt *time.Time
}

type listedDir struct {
	path string
	objs []model.Obj
}

type scanResult struct {
	rootObj    model.Obj
	items      []ObjWithParent
	listedDirs []listedDir
	failedDirs map[string]struct{}
	dirErrors  int
	rootFailed bool
	firstErr   error
}

type namedObj struct {
	model.Obj
	name string
}

func (n namedObj) GetName() string {
	return n.name
}

func BuildIndex(ctx context.Context, indexPaths, ignorePaths []string, maxDepth int, count bool) error {
	run, err := prepareBuildIndex(ctx, indexPaths, ignorePaths, maxDepth, count)
	if err != nil {
		return err
	}
	return run()
}

// StartBuildIndex validates preconditions, persists the initial running state,
// and launches the indexing job asynchronously so immediate progress polls see
// the active task without racing the worker goroutine.
func StartBuildIndex(ctx context.Context, indexPaths, ignorePaths []string, maxDepth int, count bool) error {
	run, err := prepareBuildIndex(ctx, indexPaths, ignorePaths, maxDepth, count)
	if err != nil {
		return err
	}
	go func() {
		if err := run(); err != nil && !stderrors.Is(err, errBuildIndexStopped) {
			log.Errorf("index job error: %+v", err)
		}
	}()
	return nil
}

func prepareBuildIndex(ctx context.Context, indexPaths, ignorePaths []string, maxDepth int, count bool) (func() error, error) {
	log.Infof("build index for: %+v", indexPaths)
	log.Infof("ignore paths: %+v", ignorePaths)
	requestRateLimit := setting.GetFloat(conf.IndexRequestRateLimit, 0)
	ctx = internalnet.WithRequestRateLimit(ctx, requestRateLimit)
	if requestRateLimit > 0 {
		log.Infof("index request rate limit: %.2f requests/s", requestRateLimit)
	}
	quit := make(chan struct{}, 1)
	if !Quit.CompareAndSwap(nil, &quit) {
		return nil, errs.BuildIndexIsRunning
	}

	previousProgress, err := Progress()
	if err != nil {
		log.Warnf("failed to read previous index progress: %+v", err)
		previousProgress = &model.IndexProgress{}
	}

	admin, err := op.GetAdmin()
	if err != nil {
		tracker := newIndexTracker(previousProgress, buildMode(count), cloneStorages(previousProgress.Storages))
		tracker.finish(ctx, false, err)
		Quit.Store(nil)
		return nil, err
	}

	ctx, cancel := context.WithCancel(ctx)
	var stopped atomic.Bool
	go func() {
		select {
		case <-quit:
			stopped.Store(true)
			cancel()
		case <-ctx.Done():
		}
	}()
	walkCtx := context.WithValue(ctx, conf.UserKey, admin)

	if count && len(indexPaths) == 1 && utils.FixAndCleanPath(indexPaths[0]) == "/" {
		plans, initialStatuses, activeMounts, staleMounts := planFullIndexStorages(op.GetAllStorages(), previousProgress, ignorePaths)
		tracker := newIndexTracker(previousProgress, "full", initialStatuses)
		setActiveTracker(tracker)
		tracker.flush(true)
		return func() error {
			defer func() {
				setActiveTracker(nil)
				cancel()
				Quit.Store(nil)
			}()
			return runFullIndex(walkCtx, plans, activeMounts, staleMounts, ignorePaths, maxDepth, &stopped, tracker)
		}, nil
	}

	tracker := newIndexTracker(previousProgress, "update", cloneStorages(previousProgress.Storages))
	setActiveTracker(tracker)
	tracker.flush(true)
	return func() error {
		defer func() {
			setActiveTracker(nil)
			cancel()
			Quit.Store(nil)
		}()
		return runPathsIndex(walkCtx, indexPaths, ignorePaths, maxDepth, &stopped, tracker)
	}, nil
}

func buildMode(count bool) string {
	if count {
		return "full"
	}
	return "update"
}

func buildFullIndex(ctx context.Context, allStorages []driver.Driver, previous *model.IndexProgress, ignorePaths []string, maxDepth int, stopped *atomic.Bool) error {
	plans, initialStatuses, activeMounts, staleMounts := planFullIndexStorages(allStorages, previous, ignorePaths)
	tracker := newIndexTracker(previous, "full", initialStatuses)
	setActiveTracker(tracker)
	defer setActiveTracker(nil)
	tracker.flush(true)
	return runFullIndex(ctx, plans, activeMounts, staleMounts, ignorePaths, maxDepth, stopped, tracker)
}

func runFullIndex(
	ctx context.Context,
	plans []storagePlan,
	activeMounts map[string]struct{},
	staleMounts []string,
	ignorePaths []string,
	maxDepth int,
	stopped *atomic.Bool,
	tracker *indexTracker,
) error {
	if len(plans) == 0 {
		if err := Clear(ctx); err != nil {
			tracker.finish(ctx, false, err)
			return err
		}
		tracker.mu.Lock()
		tracker.objCount = 0
		tracker.updatedAny = true
		tracker.mu.Unlock()
		tracker.finish(ctx, false, nil)
		return nil
	}

	if instance != nil && instance.Config().AutoUpdate {
		return buildFullIndexIncremental(ctx, plans, activeMounts, staleMounts, ignorePaths, maxDepth, stopped, tracker)
	}
	return buildFullIndexReplaceAll(ctx, plans, activeMounts, ignorePaths, maxDepth, stopped, tracker)
}

func buildFullIndexIncremental(
	ctx context.Context,
	plans []storagePlan,
	activeMounts map[string]struct{},
	staleMounts []string,
	ignorePaths []string,
	maxDepth int,
	stopped *atomic.Bool,
	tracker *indexTracker,
) error {
	for _, plan := range plans {
		if plan.skipped {
			continue
		}
		if stopped.Load() {
			break
		}

		tracker.setStorageStatus(plan.mountPath, model.IndexStatusScanning)
		tracker.setCurrent(model.IndexStatusScanning, plan.mountPath, plan.mountPath)

		res := scanStoragePlan(ctx, plan, activeMounts, ignorePaths, maxDepth, stopped, tracker)
		if stopped.Load() {
			tracker.setStorageStatus(plan.mountPath, model.IndexStatusStopped)
			break
		}
		if res.rootFailed {
			tracker.markStorageFailed(plan.mountPath, res.firstErr, time.Now())
			continue
		}

		tracker.setStorageStatus(plan.mountPath, model.IndexStatusWriting)
		tracker.setCurrent(model.IndexStatusWriting, plan.mountPath, plan.mountPath)

		var (
			objCount uint64
			writeErr error
		)
		if res.dirErrors == 0 && !plan.hasChildMount {
			writeErr = replaceSubtree(ctx, plan.mountPath, res.items, tracker)
			if writeErr == nil {
				if c, ok := countByPrefix(ctx, plan.mountPath); ok {
					objCount = c
				} else {
					objCount = uint64(len(res.items))
				}
			}
		} else {
			var added, deleted int
			added, deleted, writeErr = syncListedDirs(ctx, plan.mountPath, res.rootObj, res.listedDirs, res.failedDirs, tracker)
			if writeErr == nil {
				if c, ok := countByPrefix(ctx, plan.mountPath); ok {
					objCount = c
				} else {
					objCount = adjustCount(plan.prevObjCount, added, deleted)
				}
			}
		}
		if writeErr != nil {
			if stopped.Load() {
				tracker.setStorageStatus(plan.mountPath, model.IndexStatusStopped)
				break
			}
			tracker.recordError(plan.mountPath, plan.mountPath, writeErr)
			tracker.markStorageFailed(plan.mountPath, writeErr, time.Now())
			log.Errorf("write index for storage %q failed: %+v", plan.mountPath, writeErr)
			continue
		}
		tracker.markStorageCommitted(ctx, plan.mountPath, objCount, res.dirErrors > 0, time.Now())
	}

	if !stopped.Load() {
		for _, stale := range staleMounts {
			if hasAnyMountUnder(stale, activeMounts) {
				continue
			}
			if err := Del(ctx, stale); err != nil {
				log.Warnf("cleanup removed storage index %q failed: %v", stale, err)
			}
		}
	}

	progress := tracker.finish(ctx, stopped.Load(), nil)
	if stopped.Load() {
		return errBuildIndexStopped
	}
	if progress.Status == model.IndexStatusFailed || progress.Status == model.IndexStatusPartial {
		log.Warnf("index build finished with status=%s: %s", progress.Status, progress.Error)
		if progress.Status == model.IndexStatusFailed {
			return stderrors.New(progress.Error)
		}
	} else {
		log.Infof("success build index, count: %d", progress.ObjCount)
	}
	return nil
}

func buildFullIndexReplaceAll(
	ctx context.Context,
	plans []storagePlan,
	activeMounts map[string]struct{},
	ignorePaths []string,
	maxDepth int,
	stopped *atomic.Bool,
	tracker *indexTracker,
) error {
	type planScan struct {
		plan storagePlan
		res  *scanResult
	}
	scanned := make([]planScan, 0, len(plans))
	allItems := make([]ObjWithParent, 0)

	for _, plan := range plans {
		if plan.skipped {
			continue
		}
		if stopped.Load() {
			break
		}
		tracker.setStorageStatus(plan.mountPath, model.IndexStatusScanning)
		tracker.setCurrent(model.IndexStatusScanning, plan.mountPath, plan.mountPath)
		res := scanStoragePlan(ctx, plan, activeMounts, ignorePaths, maxDepth, stopped, tracker)
		if stopped.Load() {
			tracker.setStorageStatus(plan.mountPath, model.IndexStatusStopped)
			break
		}
		scanned = append(scanned, planScan{plan: plan, res: res})
		if !res.rootFailed {
			allItems = append(allItems, res.items...)
		} else {
			tracker.markStorageFailed(plan.mountPath, res.firstErr, time.Now())
		}
	}

	if stopped.Load() {
		tracker.finish(ctx, true, nil)
		return errBuildIndexStopped
	}

	// Non-incremental searchers (such as Bleve) can only rebuild via Clear.
	// Preserve an existing index on partial failure; only write partial results when starting empty.
	if tracker.totalErrors() > 0 && tracker.previous.ObjCount > 0 {
		err := fmt.Errorf("当前索引后端不支持按存储局部更新，因存在异常已保留旧索引")
		tracker.finish(ctx, false, err)
		return err
	}

	if len(allItems) == 0 && tracker.totalErrors() > 0 {
		progress := tracker.finish(ctx, false, nil)
		return stderrors.New(progress.Error)
	}

	tracker.setCurrent(model.IndexStatusWriting, "", "/")
	if err := Clear(ctx); err != nil {
		tracker.finish(ctx, false, err)
		return err
	}
	if err := batchIndexChunked(ctx, allItems, tracker); err != nil {
		tracker.finish(ctx, false, err)
		return err
	}

	now := time.Now()
	for _, entry := range scanned {
		if entry.res.rootFailed {
			continue
		}
		tracker.markStorageCommitted(ctx, entry.plan.mountPath, uint64(len(entry.res.items)), entry.res.dirErrors > 0, now)
	}
	progress := tracker.finish(ctx, false, nil)
	if progress.Status == model.IndexStatusFailed {
		return stderrors.New(progress.Error)
	}
	return nil
}

func runPathsIndex(
	ctx context.Context,
	indexPaths, ignorePaths []string,
	maxDepth int,
	stopped *atomic.Bool,
	tracker *indexTracker,
) error {
	for _, rawPath := range indexPaths {
		if stopped.Load() {
			break
		}
		indexPath := utils.FixAndCleanPath(rawPath)
		mountPath := tracker.matchingStorageMount(indexPath)
		tracker.startStorageUpdate(mountPath, indexPath)

		fi, err := fs.Get(ctx, indexPath, &fs.GetArgs{})
		if err != nil {
			if stopped.Load() {
				tracker.setStorageStatus(mountPath, model.IndexStatusStopped)
				break
			}
			getErr := fmt.Errorf("get index path %s: %w", indexPath, err)
			tracker.recordError(mountPath, indexPath, getErr)
			tracker.markStorageFailed(mountPath, getErr, time.Now())
			continue
		}

		res := scanVirtualPath(ctx, indexPath, mountPath, fi, ignorePaths, maxDepth, stopped, tracker)
		if stopped.Load() {
			tracker.setStorageStatus(mountPath, model.IndexStatusStopped)
			break
		}
		if res.rootFailed {
			tracker.markStorageFailed(mountPath, res.firstErr, time.Now())
			continue
		}

		tracker.setStorageStatus(mountPath, model.IndexStatusWriting)
		tracker.setCurrent(model.IndexStatusWriting, mountPath, indexPath)
		var writeErr error
		if res.dirErrors == 0 && indexPath != "/" && !hasChildMountInOp(indexPath) {
			writeErr = replaceSubtree(ctx, indexPath, res.items, tracker)
		} else {
			_, _, writeErr = syncListedDirs(ctx, indexPath, res.rootObj, res.listedDirs, res.failedDirs, tracker)
		}
		if writeErr != nil {
			if stopped.Load() {
				tracker.setStorageStatus(mountPath, model.IndexStatusStopped)
				break
			}
			tracker.recordError(mountPath, indexPath, writeErr)
			tracker.markStorageFailed(mountPath, writeErr, time.Now())
			continue
		}
		tracker.markPathUpdated(ctx, indexPath, res.dirErrors > 0, time.Now())
	}

	progress := tracker.finish(ctx, stopped.Load(), nil)
	if stopped.Load() {
		return errBuildIndexStopped
	}
	if progress.Status == model.IndexStatusFailed {
		return stderrors.New(progress.Error)
	}
	return nil
}

func planFullIndexStorages(
	allStorages []driver.Driver,
	previous *model.IndexProgress,
	ignorePaths []string,
) (plans []storagePlan, statuses []model.StorageIndexStatus, activeMounts map[string]struct{}, staleMounts []string) {
	prevByMount := make(map[string]model.StorageIndexStatus)
	if previous != nil {
		for _, s := range previous.Storages {
			prevByMount[utils.FixAndCleanPath(s.MountPath)] = s
		}
	}

	grouped := make(map[string][]driver.Driver)
	for _, s := range allStorages {
		mount := utils.FixAndCleanPath(utils.GetActualMountPath(s.GetStorage().MountPath))
		grouped[mount] = append(grouped[mount], s)
	}

	mounts := make([]string, 0, len(grouped))
	for mount := range grouped {
		mounts = append(mounts, mount)
	}
	sort.Slice(mounts, func(i, j int) bool {
		di := pathDepth(mounts[i])
		dj := pathDepth(mounts[j])
		if di != dj {
			return di < dj
		}
		return mounts[i] < mounts[j]
	})

	activeMounts = make(map[string]struct{}, len(mounts))
	plans = make([]storagePlan, 0, len(mounts))
	statuses = make([]model.StorageIndexStatus, 0, len(mounts))

	for _, mount := range mounts {
		group := grouped[mount]
		sort.Slice(group, func(i, j int) bool {
			return group[i].GetStorage().MountPath < group[j].GetStorage().MountPath
		})

		enabled := make([]driver.Driver, 0, len(group))
		nativeSearch := false
		for _, s := range group {
			if _, ok := s.(driver.Searcher); ok {
				nativeSearch = true
			}
			if !s.GetStorage().DisableIndex {
				enabled = append(enabled, s)
			}
		}
		ignored := matchesIgnorePath(mount, ignorePaths)
		skipped := len(enabled) == 0 || ignored
		skipReason := ""
		if len(enabled) == 0 {
			skipReason = "disabled"
		} else if ignored {
			skipReason = "ignored"
		}
		driverName := group[0].Config().Name
		if len(enabled) > 0 {
			driverName = enabled[0].Config().Name
		}

		prev := prevByMount[mount]
		status := model.IndexStatusPending
		if skipped {
			status = model.IndexStatusSkipped
		} else {
			activeMounts[mount] = struct{}{}
		}

		plans = append(plans, storagePlan{
			mountPath:     mount,
			driverName:    driverName,
			drivers:       enabled,
			skipped:       skipped,
			prevObjCount:  prev.ObjCount,
			prevUpdatedAt: cloneTime(prev.UpdatedAt),
		})
		statuses = append(statuses, model.StorageIndexStatus{
			MountPath:    mount,
			Driver:       driverName,
			Status:       status,
			SkipReason:   skipReason,
			NativeSearch: nativeSearch,
			ObjCount:     prev.ObjCount,
			UpdatedAt:    cloneTime(prev.UpdatedAt),
			LastAttempt:  cloneTime(prev.LastAttempt),
		})
	}

	for i := range plans {
		if !plans[i].skipped {
			plans[i].hasChildMount = hasAnyMountUnder(plans[i].mountPath, activeMounts)
		}
	}

	for mount := range prevByMount {
		if _, ok := activeMounts[mount]; !ok {
			staleMounts = append(staleMounts, mount)
		}
	}
	sort.Strings(staleMounts)
	return plans, statuses, activeMounts, staleMounts
}

func scanStoragePlan(
	ctx context.Context,
	plan storagePlan,
	activeMounts map[string]struct{},
	ignorePaths []string,
	maxDepth int,
	stopped *atomic.Bool,
	tracker *indexTracker,
) *scanResult {
	var lastResult *scanResult
	for i, storage := range plan.drivers {
		if stopped.Load() {
			break
		}
		res := scanSingleStorage(ctx, storage, plan.mountPath, activeMounts, ignorePaths, maxDepth, stopped, tracker, i+1 < len(plan.drivers))
		lastResult = res
		if !res.rootFailed || stopped.Load() {
			return res
		}
	}
	if lastResult == nil {
		return &scanResult{rootFailed: true, firstErr: fmt.Errorf("no enabled storage driver for %s", plan.mountPath)}
	}
	return lastResult
}

func scanSingleStorage(
	ctx context.Context,
	storage driver.Driver,
	mountPath string,
	activeMounts map[string]struct{},
	ignorePaths []string,
	maxDepth int,
	stopped *atomic.Bool,
	tracker *indexTracker,
	hasFallbackDriver bool,
) *scanResult {
	res := &scanResult{
		failedDirs: make(map[string]struct{}),
	}
	seenPaths := make(map[string]struct{})

	cb := fs.WalkCallbacks{
		OnEntry: func(objPath string, info model.Obj) error {
			if stopped.Load() {
				return errBuildIndexStopped
			}
			if matchesIgnorePath(objPath, ignorePaths) {
				return filepath.SkipDir
			}
			if objPath != mountPath {
				if _, isChildMount := activeMounts[objPath]; isChildMount {
					return filepath.SkipDir
				}
				if s, _, err := op.GetStorageAndActualPath(objPath); err == nil && s.GetStorage().DisableIndex {
					return filepath.SkipDir
				}
			}
			if objPath == mountPath {
				if mountPath != "/" {
					wrapped := namedObj{Obj: info, name: path.Base(mountPath)}
					res.rootObj = wrapped
					info = wrapped
				} else {
					res.rootObj = info
					return nil
				}
			}
			if _, exists := seenPaths[objPath]; exists {
				return nil
			}
			seenPaths[objPath] = struct{}{}
			res.items = append(res.items, ObjWithParent{
				Obj:    info,
				Parent: path.Dir(objPath),
			})
			tracker.addScanned(mountPath, objPath)
			return nil
		},
		OnDirStart: func(dirPath string) {
			tracker.onDirStart(mountPath, dirPath)
		},
		OnDirList: func(dirPath string, objs []model.Obj) {
			filtered := make([]model.Obj, 0, len(objs))
			for _, obj := range objs {
				childPath := path.Join(dirPath, obj.GetName())
				if matchesIgnorePath(childPath, ignorePaths) {
					continue
				}
				if _, isChildMount := activeMounts[childPath]; isChildMount {
					continue
				}
				filtered = append(filtered, obj)
			}
			res.listedDirs = append(res.listedDirs, listedDir{path: dirPath, objs: filtered})
		},
		OnDirError: func(dirPath string, err error) error {
			if stopped.Load() {
				return errBuildIndexStopped
			}
			res.failedDirs[dirPath] = struct{}{}
			res.dirErrors++
			if res.firstErr == nil {
				res.firstErr = err
			}
			if dirPath == mountPath {
				res.rootFailed = true
				if hasFallbackDriver {
					log.Warnf("index storage %q root failed on primary backend, trying next backend: %v", mountPath, err)
					return err
				}
			}
			tracker.recordError(mountPath, dirPath, err)
			log.Warnf("index directory %q in storage %q failed, skipping and continuing: %v", dirPath, mountPath, err)
			return nil
		},
	}

	_ = fs.WalkStorageFSWithCallbacks(ctx, storage, mountPath, maxDepth, cb)
	return res
}

func scanVirtualPath(
	ctx context.Context,
	rootPath, mountPath string,
	rootInfo model.Obj,
	ignorePaths []string,
	maxDepth int,
	stopped *atomic.Bool,
	tracker *indexTracker,
) *scanResult {
	res := &scanResult{
		rootObj:    rootInfo,
		failedDirs: make(map[string]struct{}),
	}
	seenPaths := make(map[string]struct{})

	cb := fs.WalkCallbacks{
		OnEntry: func(objPath string, info model.Obj) error {
			if stopped.Load() {
				return errBuildIndexStopped
			}
			if matchesIgnorePath(objPath, ignorePaths) {
				return filepath.SkipDir
			}
			if s, _, err := op.GetStorageAndActualPath(objPath); err == nil && s.GetStorage().DisableIndex {
				return filepath.SkipDir
			}
			if objPath == "/" {
				return nil
			}
			if _, exists := seenPaths[objPath]; exists {
				return nil
			}
			seenPaths[objPath] = struct{}{}
			res.items = append(res.items, ObjWithParent{
				Obj:    info,
				Parent: path.Dir(objPath),
			})
			tracker.addScanned(mountPath, objPath)
			return nil
		},
		OnDirStart: func(dirPath string) {
			tracker.onDirStart(mountPath, dirPath)
		},
		OnDirList: func(dirPath string, objs []model.Obj) {
			filtered := make([]model.Obj, 0, len(objs))
			for _, obj := range objs {
				childPath := path.Join(dirPath, obj.GetName())
				if matchesIgnorePath(childPath, ignorePaths) {
					continue
				}
				filtered = append(filtered, obj)
			}
			res.listedDirs = append(res.listedDirs, listedDir{path: dirPath, objs: filtered})
		},
		OnDirError: func(dirPath string, err error) error {
			if stopped.Load() {
				return errBuildIndexStopped
			}
			res.failedDirs[dirPath] = struct{}{}
			res.dirErrors++
			if res.firstErr == nil {
				res.firstErr = err
			}
			if dirPath == rootPath {
				res.rootFailed = true
			}
			tracker.recordError(mountPath, dirPath, err)
			log.Warnf("index directory %q failed, skipping and continuing: %v", dirPath, err)
			return nil
		},
	}

	_ = fs.WalkFSWithCallbacks(ctx, maxDepth, rootPath, rootInfo, cb)
	return res
}

func replaceSubtree(ctx context.Context, prefix string, items []ObjWithParent, tracker *indexTracker) error {
	if err := Del(ctx, prefix); err != nil {
		return fmt.Errorf("delete old index on %s: %w", prefix, err)
	}
	return batchIndexChunked(ctx, items, tracker)
}

func syncListedDirs(
	ctx context.Context,
	rootPath string,
	rootObj model.Obj,
	dirs []listedDir,
	failedDirs map[string]struct{},
	tracker *indexTracker,
) (added int, deleted int, err error) {
	var toAdd []ObjWithParent

	if rootPath != "/" && rootObj != nil {
		parentDir := path.Dir(rootPath)
		existingParent, getErr := instance.Get(ctx, parentDir)
		if getErr != nil {
			return 0, 0, getErr
		}
		found := false
		for _, node := range existingParent {
			if node.Name == rootObj.GetName() {
				found = true
				break
			}
		}
		if !found {
			toAdd = append(toAdd, ObjWithParent{Parent: parentDir, Obj: rootObj})
		}
	}

	for _, dir := range dirs {
		existing, getErr := instance.Get(ctx, dir.path)
		if getErr != nil {
			return added, deleted, getErr
		}
		curByName := make(map[string]model.Obj, len(dir.objs))
		for _, obj := range dir.objs {
			curByName[obj.GetName()] = obj
		}
		oldByName := make(map[string]model.SearchNode, len(existing))
		for _, node := range existing {
			oldByName[node.Name] = node
			childPath := path.Join(dir.path, node.Name)
			cur, stillExists := curByName[node.Name]
			if !stillExists {
				if op.HasStorage(childPath) {
					continue
				}
				if _, isFailed := failedDirs[childPath]; isFailed {
					continue
				}
				if delErr := instance.Del(ctx, childPath); delErr != nil {
					return added, deleted, delErr
				}
				deleted++
				continue
			}
			// Replace changed files or type-flipped nodes, never deleting a still-existing directory subtree.
			if node.IsDir != cur.IsDir() || (!cur.IsDir() && node.Size != cur.GetSize()) {
				if delErr := instance.Del(ctx, childPath); delErr != nil {
					return added, deleted, delErr
				}
				deleted++
				delete(oldByName, node.Name)
			}
		}
		for _, obj := range dir.objs {
			if _, exists := oldByName[obj.GetName()]; !exists {
				toAdd = append(toAdd, ObjWithParent{Parent: dir.path, Obj: obj})
			}
		}
	}

	if err := batchIndexChunked(ctx, toAdd, tracker); err != nil {
		return added, deleted, err
	}
	return len(toAdd), deleted, nil
}

func batchIndexChunked(ctx context.Context, items []ObjWithParent, tracker *indexTracker) error {
	total := uint64(len(items))
	if tracker != nil {
		tracker.setWriteProgress(0, total)
	}
	for start := 0; start < len(items); start += searchBatchSize {
		end := min(start+searchBatchSize, len(items))
		if err := BatchIndex(ctx, items[start:end]); err != nil {
			return err
		}
		if tracker != nil {
			tracker.setWriteProgress(uint64(end), total)
		}
	}
	return nil
}

func matchesIgnorePath(target string, ignorePaths []string) bool {
	for _, avoid := range ignorePaths {
		if avoid != "" && strings.HasPrefix(target, avoid) {
			return true
		}
	}
	return false
}

func hasAnyMountUnder(parentMount string, activeMounts map[string]struct{}) bool {
	for mount := range activeMounts {
		if mount != parentMount && utils.IsSubPath(parentMount, mount) {
			return true
		}
	}
	return false
}

func hasChildMountInOp(targetPath string) bool {
	targetPath = utils.FixAndCleanPath(targetPath)
	for _, s := range op.GetAllStorages() {
		mount := utils.FixAndCleanPath(utils.GetActualMountPath(s.GetStorage().MountPath))
		if mount != targetPath && utils.IsSubPath(targetPath, mount) {
			return true
		}
	}
	return false
}

func pathDepth(p string) int {
	p = utils.FixAndCleanPath(p)
	if p == "/" {
		return 0
	}
	return strings.Count(p, "/")
}

func cloneStorages(in []model.StorageIndexStatus) []model.StorageIndexStatus {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.StorageIndexStatus, len(in))
	copy(out, in)
	return out
}

func adjustCount(base uint64, added, deleted int) uint64 {
	next := int64(base) + int64(added) - int64(deleted)
	if next < 0 {
		return 0
	}
	return uint64(next)
}

func Del(ctx context.Context, prefix string) error {
	return instance.Del(ctx, prefix)
}

func Clear(ctx context.Context) error {
	return instance.Clear(ctx)
}

func Config(ctx context.Context) searcher.Config {
	return instance.Config()
}

func Update(ctx context.Context, parent string, objs []model.Obj) {
	if instance == nil || !instance.Config().AutoUpdate || !setting.GetBool(conf.AutoUpdateIndex) || Running() {
		return
	}
	if isIgnorePath(parent) {
		return
	}
	// only update when index have built
	progress, err := Progress()
	if err != nil {
		log.Errorf("update search index error while get progress: %+v", err)
		return
	}
	if !progress.IsDone {
		return
	}

	// Use task queue for Meilisearch to avoid race conditions with async indexing
	if msInstance, ok := instance.(interface {
		EnqueueUpdate(parent string, objs []model.Obj)
	}); ok {
		// Enqueue task for async processing (diff calculation happens at consumption time)
		msInstance.EnqueueUpdate(parent, objs)
		return
	}

	unlock := lockUpdate(parent)
	defer unlock()

	nodes, err := instance.Get(ctx, parent)
	if err != nil {
		log.Errorf("update search index error while get nodes: %+v", err)
		return
	}
	now := mapset.NewSet[string]()
	for i := range objs {
		now.Add(objs[i].GetName())
	}
	old := mapset.NewSet[string]()
	for i := range nodes {
		old.Add(nodes[i].Name)
	}
	// delete data that no longer exists
	toDelete := old.Difference(now)
	toAdd := now.Difference(old)
	deletedCount := 0
	for i := range nodes {
		if toDelete.Contains(nodes[i].Name) && !op.HasStorage(path.Join(parent, nodes[i].Name)) {
			log.Debugf("delete index: %s", path.Join(parent, nodes[i].Name))
			err = instance.Del(ctx, path.Join(parent, nodes[i].Name))
			if err != nil {
				log.Errorf("update search index error while del old node: %+v", err)
				return
			}
			deletedCount++
		}
	}
	// collect files and folders to add in batch
	var toAddObjs []ObjWithParent
	for i := range objs {
		if toAdd.Contains(objs[i].GetName()) {
			log.Debugf("add index: %s", path.Join(parent, objs[i].GetName()))
			toAddObjs = append(toAddObjs, ObjWithParent{
				Parent: parent,
				Obj:    objs[i],
			})
		}
	}
	// batch index all files and folders at once
	if len(toAddObjs) > 0 {
		err = BatchIndex(ctx, toAddObjs)
		if err != nil {
			log.Errorf("update search index error while batch index new nodes: %+v", err)
			return
		}
	}
	recordAutoUpdate(ctx, parent, len(toAddObjs), deletedCount)
}

func init() {
	op.RegisterObjsUpdateHook(Update)
}
