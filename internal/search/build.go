package search

import (
	"context"
	stderrors "errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	internalnet "github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/search/searcher"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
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

func BuildIndex(ctx context.Context, indexPaths, ignorePaths []string, maxDepth int, count bool) error {
	log.Infof("build index for: %+v", indexPaths)
	log.Infof("ignore paths: %+v", ignorePaths)
	requestRateLimit := setting.GetFloat(conf.IndexRequestRateLimit, 0)
	ctx = internalnet.WithRequestRateLimit(ctx, requestRateLimit)
	if requestRateLimit > 0 {
		log.Infof("index request rate limit: %.2f requests/s", requestRateLimit)
	}
	quit := make(chan struct{}, 1)
	if !Quit.CompareAndSwap(nil, &quit) {
		return errs.BuildIndexIsRunning
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer Quit.Store(nil)

	var stopped atomic.Bool
	go func() {
		select {
		case <-quit:
			stopped.Store(true)
			cancel()
		case <-ctx.Done():
		}
	}()

	previousProgress := &model.IndexProgress{}
	if count {
		if progress, err := Progress(); err != nil {
			log.Warnf("failed to read previous index progress: %+v", err)
		} else {
			previousProgress = progress
		}
	}

	var scannedCount uint64
	existingIndexPreserved := true
	var lastProgressWrite time.Time
	writeRunningProgress := func(objCount uint64) {
		if !count {
			return
		}
		WriteProgress(&model.IndexProgress{
			ObjCount:        objCount,
			ScannedCount:    scannedCount,
			IsDone:          false,
			LastDoneTime:    previousProgress.LastDoneTime,
			LastAttemptTime: previousProgress.LastAttemptTime,
		})
		lastProgressWrite = time.Now()
	}
	finish := func(indexedCount uint64, err error) error {
		if !count {
			return err
		}
		WriteProgress(completedBuildProgress(previousProgress, indexedCount, scannedCount, existingIndexPreserved, time.Now(), err))
		if err != nil {
			log.Errorf("index build failed after scanning %d objects; existing index preserved: %t; error: %+v", scannedCount, existingIndexPreserved, err)
		}
		return err
	}

	admin, err := op.GetAdmin()
	if err != nil {
		return finish(0, err)
	}
	if count {
		writeRunningProgress(previousProgress.ObjCount)
	}

	walkCtx := context.WithValue(ctx, conf.UserKey, admin)
	staged := make([]ObjWithParent, 0)
	stagedPaths := make(map[string]struct{})
	walkFn := func(objPath string, info model.Obj) error {
		if stopped.Load() {
			return filepath.SkipDir
		}
		for _, avoidPath := range ignorePaths {
			if strings.HasPrefix(objPath, avoidPath) {
				return filepath.SkipDir
			}
		}
		if storage, _, err := op.GetStorageAndActualPath(objPath); err == nil && storage.GetStorage().DisableIndex {
			return filepath.SkipDir
		}
		if objPath == "/" {
			return nil
		}
		if _, exists := stagedPaths[objPath]; exists {
			return nil
		}
		stagedPaths[objPath] = struct{}{}
		staged = append(staged, ObjWithParent{
			Obj:    info,
			Parent: path.Dir(objPath),
		})
		scannedCount++
		if scannedCount%100 == 0 && time.Since(lastProgressWrite) >= time.Second {
			writeRunningProgress(previousProgress.ObjCount)
		}
		return nil
	}

	for _, indexPath := range indexPaths {
		if stopped.Load() {
			return finish(0, errBuildIndexStopped)
		}
		if count && indexPath == "/" {
			if storages := op.GetAllStorages(); len(storages) > 0 {
				var walkErrs []error
				for _, storage := range storages {
					if stopped.Load() {
						break
					}
					if storage.GetStorage().DisableIndex {
						continue
					}
					mountPath := storage.GetStorage().MountPath
					if err := fs.WalkStorageFS(walkCtx, storage, mountPath, maxDepth, walkFn); err != nil {
						if stopped.Load() {
							break
						}
						walkErrs = append(walkErrs, fmt.Errorf("storage %q (%s): %w", mountPath, storage.Config().Name, err))
						log.Errorf("index storage %q (%s) failed after scanning %d objects: %+v", mountPath, storage.Config().Name, scannedCount, err)
					}
				}
				if stopped.Load() {
					return finish(0, errBuildIndexStopped)
				}
				if len(walkErrs) > 0 {
					return finish(0, stderrors.Join(walkErrs...))
				}
				writeRunningProgress(previousProgress.ObjCount)
				continue
			}
		}

		fi, err := fs.Get(ctx, indexPath, &fs.GetArgs{})
		if err != nil {
			if stopped.Load() {
				return finish(0, errBuildIndexStopped)
			}
			return finish(0, fmt.Errorf("get index path %s: %w", indexPath, err))
		}
		// TODO: run walkFS concurrently
		if err := fs.WalkFS(walkCtx, maxDepth, indexPath, fi, walkFn); err != nil {
			if stopped.Load() {
				return finish(0, errBuildIndexStopped)
			}
			return finish(0, fmt.Errorf("walk index path %s: %w", indexPath, err))
		}
		if stopped.Load() {
			return finish(0, errBuildIndexStopped)
		}
		writeRunningProgress(previousProgress.ObjCount)
	}

	// Replace existing entries only after every storage walk has succeeded.
	if count {
		existingIndexPreserved = false
		if err := Clear(ctx); err != nil {
			return finish(0, err)
		}
		writeRunningProgress(0)
	} else {
		for _, indexPath := range indexPaths {
			if err := Del(ctx, indexPath); err != nil {
				return fmt.Errorf("delete old index on %s: %w", indexPath, err)
			}
		}
	}

	for start := 0; start < len(staged); start += searchBatchSize {
		end := min(start+searchBatchSize, len(staged))
		if err := BatchIndex(ctx, staged[start:end]); err != nil {
			return finish(uint64(start), err)
		}
		writeRunningProgress(uint64(end))
	}
	log.Infof("success build index, count: %d", len(staged))
	return finish(uint64(len(staged)), nil)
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
	for i := range nodes {
		if toDelete.Contains(nodes[i].Name) && !op.HasStorage(path.Join(parent, nodes[i].Name)) {
			log.Debugf("delete index: %s", path.Join(parent, nodes[i].Name))
			err = instance.Del(ctx, path.Join(parent, nodes[i].Name))
			if err != nil {
				log.Errorf("update search index error while del old node: %+v", err)
				return
			}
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
}

func init() {
	op.RegisterObjsUpdateHook(Update)
}
