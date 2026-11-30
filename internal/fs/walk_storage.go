package fs

import (
	"context"
	"fmt"
	"path"
	"path/filepath"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

// WalkCallbacks receives traversal events during indexing.
// Returning filepath.SkipDir from OnEntry skips descending into a directory.
// Returning nil from OnDirError skips only the failed directory and continues
// walking siblings; returning a non-nil error aborts the walk.
type WalkCallbacks struct {
	OnEntry    func(reqPath string, info model.Obj) error
	OnDirStart func(dirPath string)
	OnDirList  func(dirPath string, objs []model.Obj)
	OnDirError func(dirPath string, err error) error
}

// WalkStorageFS traverses one concrete storage instead of resolving each path
// through the balanced-storage selector.
func WalkStorageFS(ctx context.Context, storage driver.Driver, mountPath string, depth int, walkFn func(reqPath string, info model.Obj) error) error {
	return WalkStorageFSWithCallbacks(ctx, storage, mountPath, depth, WalkCallbacks{
		OnEntry: walkFn,
	})
}

func WalkStorageFSWithCallbacks(ctx context.Context, storage driver.Driver, mountPath string, depth int, cb WalkCallbacks) error {
	mountPath = utils.FixAndCleanPath(mountPath)
	ctx = context.WithValue(ctx, conf.SkipHookKey, struct{}{})
	root, err := op.Get(ctx, storage, "/")
	if err != nil {
		if cb.OnDirError != nil {
			return cb.OnDirError(mountPath, err)
		}
		return fmt.Errorf("get storage root %q: %w", mountPath, err)
	}
	return walkStorageFS(ctx, storage, mountPath, "/", depth, root, cb)
}

func walkStorageFS(ctx context.Context, storage driver.Driver, mountPath, actualPath string, depth int, info model.Obj, cb WalkCallbacks) error {
	reqPath := mountPath
	if actualPath != "/" {
		reqPath = path.Join(mountPath, actualPath)
	}
	if cb.OnEntry != nil {
		if err := cb.OnEntry(reqPath, info); err != nil {
			if info.IsDir() && err == filepath.SkipDir {
				return nil
			}
			return err
		}
	}
	if !info.IsDir() || depth == 0 {
		return nil
	}
	if cb.OnDirStart != nil {
		cb.OnDirStart(reqPath)
	}
	meta, _ := op.GetNearestMeta(reqPath)
	objs, err := op.List(context.WithValue(ctx, conf.MetaKey, meta), storage, actualPath, model.ListArgs{SkipHook: true})
	if err != nil {
		if cb.OnDirError != nil {
			return cb.OnDirError(reqPath, err)
		}
		return fmt.Errorf("list directory %q in storage %q: %w", reqPath, mountPath, err)
	}
	if cb.OnDirList != nil {
		cb.OnDirList(reqPath, objs)
	}
	for _, fileInfo := range objs {
		childPath := path.Join(actualPath, fileInfo.GetName())
		if err := walkStorageFS(ctx, storage, mountPath, childPath, depth-1, fileInfo, cb); err != nil {
			if err == filepath.SkipDir {
				break
			}
			return err
		}
	}
	return nil
}

// WalkFSWithCallbacks traverses the virtual filesystem starting at name and
// reports directory listing successes and errors through cb.
func WalkFSWithCallbacks(ctx context.Context, depth int, name string, info model.Obj, cb WalkCallbacks) error {
	if cb.OnEntry != nil {
		if err := cb.OnEntry(name, info); err != nil {
			if info.IsDir() && err == filepath.SkipDir {
				return nil
			}
			return err
		}
	}
	if !info.IsDir() || depth == 0 {
		return nil
	}
	if cb.OnDirStart != nil {
		cb.OnDirStart(name)
	}
	meta, _ := op.GetNearestMeta(name)
	objs, err := List(context.WithValue(ctx, conf.MetaKey, meta), name, &ListArgs{})
	if err != nil {
		if cb.OnDirError != nil {
			return cb.OnDirError(name, err)
		}
		return fmt.Errorf("list directory %q: %w", name, err)
	}
	if cb.OnDirList != nil {
		cb.OnDirList(name, objs)
	}
	for _, fileInfo := range objs {
		childPath := path.Join(name, fileInfo.GetName())
		if err := WalkFSWithCallbacks(ctx, depth-1, childPath, fileInfo, cb); err != nil {
			if err == filepath.SkipDir {
				break
			}
			return err
		}
	}
	return nil
}
