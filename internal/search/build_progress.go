package search

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/search/searcher"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

const (
	maxRecordedIndexErrors = 50
	maxIndexErrorRunes     = 240
	progressFlushInterval  = time.Second
)

var (
	progressMu      sync.Mutex
	activeTrackerMu sync.RWMutex
	activeTracker   *indexTracker
)

func setActiveTracker(t *indexTracker) {
	activeTrackerMu.Lock()
	activeTracker = t
	activeTrackerMu.Unlock()
}

func getActiveTracker() *indexTracker {
	activeTrackerMu.RLock()
	t := activeTracker
	activeTrackerMu.RUnlock()
	return t
}

func supportsIncrementalUpdate() bool {
	return instance != nil && instance.Config().AutoUpdate
}

func normalizeIndexProgress(progress *model.IndexProgress) {
	if progress.Error != "" && progress.LastAttemptTime == nil {
		progress.LastAttemptTime = progress.LastDoneTime
		progress.LastDoneTime = nil
	}
	if !Running() && !progress.IsDone &&
		(progress.Status == model.IndexStatusScanning || progress.Status == model.IndexStatusWriting) {
		progress.IsDone = true
		progress.Status = model.IndexStatusStopped
		progress.CurrentStorage = ""
		progress.CurrentPath = ""
		progress.WrittenCount = 0
		progress.WriteTotal = 0
		if progress.Error == "" {
			progress.Error = "上次索引因服务重启中断（已完成部分的索引已保留）"
		}
	}
	if progress.Status == "" {
		switch {
		case !progress.IsDone:
			progress.Status = model.IndexStatusIdle
		case progress.Error != "":
			if progress.LastDoneTime != nil && progress.LastAttemptTime != nil && progress.LastDoneTime.Equal(*progress.LastAttemptTime) {
				progress.Status = model.IndexStatusPartial
			} else {
				progress.Status = model.IndexStatusFailed
			}
		case progress.LastDoneTime != nil:
			progress.Status = model.IndexStatusDone
		default:
			progress.Status = model.IndexStatusIdle
		}
	}
}

func countStorageStatuses(storages []model.StorageIndexStatus) (total, done, failed int) {
	for _, s := range storages {
		switch s.Status {
		case model.IndexStatusSkipped:
			continue
		case model.IndexStatusDone, model.IndexStatusPartial:
			total++
			done++
		case model.IndexStatusFailed:
			total++
			failed++
		default:
			total++
		}
	}
	return total, done, failed
}

func mergeIdleStorages(progress *model.IndexProgress) {
	allStorages := op.GetAllStorages()
	if len(allStorages) == 0 {
		return
	}
	_, statuses, _, _ := planFullIndexStorages(allStorages, progress, conf.SlicesMap[conf.IgnorePaths])
	prevByMount := make(map[string]model.StorageIndexStatus, len(progress.Storages))
	for _, s := range progress.Storages {
		prevByMount[utils.FixAndCleanPath(s.MountPath)] = s
	}
	for i := range statuses {
		s := &statuses[i]
		if s.Status == model.IndexStatusSkipped {
			continue
		}
		prev, ok := prevByMount[s.MountPath]
		if ok && prev.Status != "" &&
			prev.Status != model.IndexStatusSkipped &&
			prev.Status != model.IndexStatusPending &&
			prev.Status != model.IndexStatusScanning &&
			prev.Status != model.IndexStatusWriting {
			s.Status = prev.Status
			s.ErrorCount = prev.ErrorCount
			s.Error = prev.Error
		} else {
			s.Status = model.IndexStatusIdle
		}
	}
	progress.Storages = statuses
	progress.TotalStorages, progress.DoneStorages, progress.FailedStorages = countStorageStatuses(statuses)
}

type indexTracker struct {
	mu             sync.Mutex
	previous       *model.IndexProgress
	mode           string
	startedAt      time.Time
	lastFlush      time.Time
	status         string
	currentStorage string
	currentPath    string
	objCount       uint64
	scannedCount   uint64
	scannedDirs    uint64
	writtenCount   uint64
	writeTotal     uint64
	lastDoneTime   *time.Time
	storages       []model.StorageIndexStatus
	storageIdx     map[string]int
	errors         []model.IndexErrorItem
	errorCount     int
	updatedAny     bool
}

func newIndexTracker(previous *model.IndexProgress, mode string, storages []model.StorageIndexStatus) *indexTracker {
	if previous == nil {
		previous = &model.IndexProgress{}
	}
	now := time.Now()
	idx := make(map[string]int, len(storages))
	for i := range storages {
		idx[storages[i].MountPath] = i
	}
	return &indexTracker{
		previous:     previous,
		mode:         mode,
		startedAt:    now,
		status:       model.IndexStatusScanning,
		objCount:     previous.ObjCount,
		lastDoneTime: cloneTime(previous.LastDoneTime),
		storages:     storages,
		storageIdx:   idx,
	}
}

func (t *indexTracker) liveSnapshot() *model.IndexProgress {
	t.mu.Lock()
	snap := t.snapshotLocked(false, t.status, time.Now(), t.runningErrorSummaryLocked())
	t.mu.Unlock()
	return snap
}

func (t *indexTracker) totalErrors() int {
	t.mu.Lock()
	n := t.errorCount
	t.mu.Unlock()
	return n
}

func (t *indexTracker) matchingStorageMount(targetPath string) string {
	t.mu.Lock()
	idx := findMatchingStorageIndex(t.storages, targetPath)
	mount := ""
	if idx >= 0 {
		mount = t.storages[idx].MountPath
	}
	t.mu.Unlock()
	return mount
}

func (t *indexTracker) setStorageStatus(mountPath, status string) {
	t.mu.Lock()
	if i, ok := t.storageIdx[mountPath]; ok {
		t.storages[i].Status = status
	}
	t.mu.Unlock()
}

func (t *indexTracker) startStorageUpdate(mountPath, targetPath string) {
	t.mu.Lock()
	t.status = model.IndexStatusScanning
	t.currentStorage = mountPath
	t.currentPath = targetPath
	t.writtenCount = 0
	t.writeTotal = 0
	if i, ok := t.storageIdx[mountPath]; ok {
		s := &t.storages[i]
		s.Status = model.IndexStatusScanning
		s.ScannedCount = 0
		s.ScannedDirs = 0
		s.ErrorCount = 0
		s.Error = ""
	}
	now := time.Now()
	t.lastFlush = now
	snap := t.snapshotLocked(false, t.status, now, t.runningErrorSummaryLocked())
	t.mu.Unlock()
	WriteProgress(snap)
}

func (t *indexTracker) onDirStart(mountPath, dirPath string) {
	t.mu.Lock()
	t.scannedDirs++
	t.currentStorage = mountPath
	t.currentPath = dirPath
	if i, ok := t.storageIdx[mountPath]; ok {
		t.storages[i].ScannedDirs++
	}
	var snap *model.IndexProgress
	now := time.Now()
	if now.Sub(t.lastFlush) >= progressFlushInterval {
		t.lastFlush = now
		snap = t.snapshotLocked(false, t.status, now, t.runningErrorSummaryLocked())
	}
	t.mu.Unlock()
	if snap != nil {
		WriteProgress(snap)
	}
}

func (t *indexTracker) addScanned(mountPath, curPath string) {
	t.mu.Lock()
	t.scannedCount++
	t.currentStorage = mountPath
	t.currentPath = curPath
	if i, ok := t.storageIdx[mountPath]; ok {
		t.storages[i].ScannedCount++
	}
	var snap *model.IndexProgress
	now := time.Now()
	if now.Sub(t.lastFlush) >= progressFlushInterval {
		t.lastFlush = now
		snap = t.snapshotLocked(false, t.status, now, t.runningErrorSummaryLocked())
	}
	t.mu.Unlock()
	if snap != nil {
		WriteProgress(snap)
	}
}

func (t *indexTracker) setCurrent(status, mountPath, curPath string) {
	t.mu.Lock()
	t.status = status
	t.currentStorage = mountPath
	t.currentPath = curPath
	if status != model.IndexStatusWriting {
		t.writtenCount = 0
		t.writeTotal = 0
	}
	now := time.Now()
	t.lastFlush = now
	snap := t.snapshotLocked(false, t.status, now, t.runningErrorSummaryLocked())
	t.mu.Unlock()
	WriteProgress(snap)
}

func (t *indexTracker) setWriteProgress(written, total uint64) {
	t.mu.Lock()
	t.writtenCount = written
	t.writeTotal = total
	var snap *model.IndexProgress
	now := time.Now()
	if now.Sub(t.lastFlush) >= progressFlushInterval {
		t.lastFlush = now
		snap = t.snapshotLocked(false, t.status, now, t.runningErrorSummaryLocked())
	}
	t.mu.Unlock()
	if snap != nil {
		WriteProgress(snap)
	}
}

func (t *indexTracker) recordError(mountPath, errPath string, err error) {
	if err == nil {
		return
	}
	msg := truncateRunes(err.Error(), maxIndexErrorRunes)
	t.mu.Lock()
	t.errorCount++
	if len(t.errors) < maxRecordedIndexErrors {
		t.errors = append(t.errors, model.IndexErrorItem{
			Storage: mountPath,
			Path:    errPath,
			Error:   msg,
			Time:    time.Now(),
		})
	}
	if i, ok := t.storageIdx[mountPath]; ok {
		t.storages[i].ErrorCount++
		if t.storages[i].Error == "" {
			t.storages[i].Error = msg
		}
	}
	var snap *model.IndexProgress
	now := time.Now()
	if t.errorCount == 1 || now.Sub(t.lastFlush) >= progressFlushInterval {
		t.lastFlush = now
		snap = t.snapshotLocked(false, t.status, now, t.runningErrorSummaryLocked())
	}
	t.mu.Unlock()
	if snap != nil {
		WriteProgress(snap)
	}
}

func (t *indexTracker) markStorageCommitted(ctx context.Context, mountPath string, objCount uint64, partial bool, now time.Time) {
	totalCount, hasTotal := countTotal(ctx)

	t.mu.Lock()
	if i, ok := t.storageIdx[mountPath]; ok {
		s := &t.storages[i]
		if partial {
			s.Status = model.IndexStatusPartial
		} else {
			s.Status = model.IndexStatusDone
			s.Error = ""
		}
		s.ObjCount = objCount
		s.UpdatedAt = cloneTime(&now)
		s.LastAttempt = cloneTime(&now)
	}
	t.updatedAny = true
	t.lastDoneTime = cloneTime(&now)
	t.writtenCount = 0
	t.writeTotal = 0
	t.applyTotalCountLocked(totalCount, hasTotal)
	t.lastFlush = now
	snap := t.snapshotLocked(false, t.status, now, t.runningErrorSummaryLocked())
	t.mu.Unlock()
	WriteProgress(snap)
}

func (t *indexTracker) markStorageFailed(mountPath string, err error, now time.Time) {
	t.mu.Lock()
	if i, ok := t.storageIdx[mountPath]; ok {
		s := &t.storages[i]
		s.Status = model.IndexStatusFailed
		s.LastAttempt = cloneTime(&now)
		if err != nil {
			s.Error = truncateRunes(err.Error(), maxIndexErrorRunes)
		}
	}
	t.writtenCount = 0
	t.writeTotal = 0
	t.lastFlush = now
	snap := t.snapshotLocked(false, t.status, now, t.runningErrorSummaryLocked())
	t.mu.Unlock()
	WriteProgress(snap)
}

func (t *indexTracker) markPathUpdated(ctx context.Context, updatedPath string, partial bool, now time.Time) {
	t.mu.Lock()
	idx := findMatchingStorageIndex(t.storages, updatedPath)
	mountPath := ""
	if idx >= 0 {
		mountPath = t.storages[idx].MountPath
	}
	t.mu.Unlock()

	var (
		storageCount    uint64
		hasStorageCount bool
	)
	if mountPath != "" {
		storageCount, hasStorageCount = countByPrefix(ctx, mountPath)
	}
	totalCount, hasTotal := countTotal(ctx)

	t.mu.Lock()
	t.updatedAny = true
	t.lastDoneTime = cloneTime(&now)
	t.writtenCount = 0
	t.writeTotal = 0
	if idx >= 0 && idx < len(t.storages) {
		s := &t.storages[idx]
		if partial {
			s.Status = model.IndexStatusPartial
		} else {
			s.Status = model.IndexStatusDone
			s.Error = ""
		}
		s.UpdatedAt = cloneTime(&now)
		s.LastAttempt = cloneTime(&now)
		if hasStorageCount {
			s.ObjCount = storageCount
		}
	}
	t.applyTotalCountLocked(totalCount, hasTotal)
	t.lastFlush = now
	snap := t.snapshotLocked(false, t.status, now, t.runningErrorSummaryLocked())
	t.mu.Unlock()
	WriteProgress(snap)
}

func (t *indexTracker) applyTotalCountLocked(total uint64, hasTotal bool) {
	if hasTotal {
		t.objCount = total
		return
	}
	if len(t.storages) > 0 {
		var sum uint64
		for _, s := range t.storages {
			if s.Status != model.IndexStatusSkipped {
				sum += s.ObjCount
			}
		}
		t.objCount = sum
	}
}

func (t *indexTracker) runningErrorSummaryLocked() string {
	if t.errorCount == 0 {
		return ""
	}
	first := ""
	if len(t.errors) > 0 {
		first = fmt.Sprintf("：%s (%s)", t.errors[0].Path, t.errors[0].Error)
	}
	return fmt.Sprintf("索引进行中（已跳过 %d 处错误，继续索引其他目录）%s", t.errorCount, first)
}

func (t *indexTracker) snapshotLocked(isDone bool, status string, now time.Time, errSummary string) *model.IndexProgress {
	total, done, failed := countStorageStatuses(t.storages)
	storagesCopy := append([]model.StorageIndexStatus(nil), t.storages...)
	errorsCopy := append([]model.IndexErrorItem(nil), t.errors...)
	p := &model.IndexProgress{
		ObjCount:        t.objCount,
		ScannedCount:    t.scannedCount,
		ScannedDirs:     t.scannedDirs,
		IsDone:          isDone,
		Status:          status,
		Mode:            t.mode,
		SupportsUpdate:  supportsIncrementalUpdate(),
		StartedAt:       cloneTime(&t.startedAt),
		UpdatedAt:       cloneTime(&now),
		LastDoneTime:    cloneTime(t.lastDoneTime),
		LastAttemptTime: cloneTime(t.previous.LastAttemptTime),
		TotalStorages:   total,
		DoneStorages:    done,
		FailedStorages:  failed,
		ErrorCount:      t.errorCount,
		Error:           errSummary,
		Storages:        storagesCopy,
		Errors:          errorsCopy,
	}
	if !isDone {
		p.CurrentStorage = t.currentStorage
		p.CurrentPath = t.currentPath
		p.WrittenCount = t.writtenCount
		p.WriteTotal = t.writeTotal
	} else {
		p.LastAttemptTime = cloneTime(&now)
	}
	return p
}

func (t *indexTracker) flush(force bool) {
	t.mu.Lock()
	now := time.Now()
	if !force && now.Sub(t.lastFlush) < progressFlushInterval {
		t.mu.Unlock()
		return
	}
	t.lastFlush = now
	snap := t.snapshotLocked(false, t.status, now, t.runningErrorSummaryLocked())
	t.mu.Unlock()
	WriteProgress(snap)
}

func (t *indexTracker) finish(ctx context.Context, stopped bool, fatalErr error) *model.IndexProgress {
	totalCount, hasTotal := countTotal(ctx)
	now := time.Now()

	t.mu.Lock()
	t.applyTotalCountLocked(totalCount, hasTotal)
	total, done, failed := countStorageStatuses(t.storages)

	var status, errSummary string
	switch {
	case stopped:
		status = model.IndexStatusStopped
		if t.updatedAny {
			if t.mode == "full" && total > 0 {
				errSummary = fmt.Sprintf("索引已手动停止（已更新 %d/%d 个存储，其余保留旧索引）", done, total)
			} else {
				errSummary = "索引更新已手动停止（已完成部分已生效，其余保留旧索引）"
			}
		} else {
			errSummary = "索引已手动停止（已保留旧索引）"
		}
	case fatalErr != nil && !t.updatedAny:
		status = model.IndexStatusFailed
		errSummary = fmt.Sprintf("索引失败（已保留旧索引）：%s", truncateRunes(fatalErr.Error(), maxIndexErrorRunes))
	case t.errorCount == 0 && fatalErr == nil:
		status = model.IndexStatusDone
		t.lastDoneTime = cloneTime(&now)
	case t.updatedAny:
		status = model.IndexStatusPartial
		t.lastDoneTime = cloneTime(&now)
		details := t.formatErrorPreviewLocked(fatalErr)
		if t.mode == "full" && total > 0 {
			if failed > 0 {
				errSummary = fmt.Sprintf("部分索引已更新（%d/%d 个存储已更新，%d 个存储失败，共 %d 处错误；异常目录已保留旧索引）：%s",
					done, total, failed, t.errorCount, details)
			} else {
				errSummary = fmt.Sprintf("索引已更新（%d/%d 个存储完成，跳过 %d 处异常目录并保留其旧索引）：%s",
					done, total, t.errorCount, details)
			}
		} else {
			errSummary = fmt.Sprintf("部分目录已更新（跳过 %d 处异常目录并保留其旧索引）：%s", t.errorCount, details)
		}
	default:
		status = model.IndexStatusFailed
		details := t.formatErrorPreviewLocked(fatalErr)
		errSummary = fmt.Sprintf("索引失败（共 %d 处错误，已保留旧索引）：%s", max(t.errorCount, 1), details)
	}

	t.writtenCount = 0
	t.writeTotal = 0
	progress := t.snapshotLocked(true, status, now, errSummary)
	t.mu.Unlock()
	WriteProgress(progress)
	return progress
}

func (t *indexTracker) formatErrorPreviewLocked(extra error) string {
	const maxItems = 3
	parts := make([]string, 0, maxItems+1)
	for i := 0; i < len(t.errors) && i < maxItems; i++ {
		item := t.errors[i]
		parts = append(parts, fmt.Sprintf("%s: %s", item.Path, item.Error))
	}
	if extra != nil && len(parts) < maxItems {
		parts = append(parts, truncateRunes(extra.Error(), maxIndexErrorRunes))
	}
	if t.errorCount > len(parts) {
		parts = append(parts, fmt.Sprintf("等共 %d 处错误", t.errorCount))
	}
	return strings.Join(parts, "; ")
}

func recordAutoUpdate(ctx context.Context, parent string, added, deleted int) {
	if added == 0 && deleted == 0 {
		return
	}
	progressMu.Lock()
	defer progressMu.Unlock()

	if Running() {
		return
	}
	progress, err := readProgressUnlocked()
	if err != nil || !progress.IsDone {
		return
	}
	now := time.Now()
	progress.LastDoneTime = cloneTime(&now)
	progress.UpdatedAt = cloneTime(&now)
	if total, ok := countTotal(ctx); ok {
		progress.ObjCount = total
	} else {
		next := int64(progress.ObjCount) + int64(added) - int64(deleted)
		if next < 0 {
			next = 0
		}
		progress.ObjCount = uint64(next)
	}
	if idx := findMatchingStorageIndex(progress.Storages, parent); idx >= 0 {
		progress.Storages[idx].UpdatedAt = cloneTime(&now)
		if c, ok := countByPrefix(ctx, progress.Storages[idx].MountPath); ok {
			progress.Storages[idx].ObjCount = c
		} else {
			next := int64(progress.Storages[idx].ObjCount) + int64(added) - int64(deleted)
			if next < 0 {
				next = 0
			}
			progress.Storages[idx].ObjCount = uint64(next)
		}
	}
	writeProgressUnlocked(progress)
}

func findMatchingStorageIndex(storages []model.StorageIndexStatus, targetPath string) int {
	targetPath = utils.FixAndCleanPath(targetPath)
	bestIdx := -1
	bestLen := -1
	for i, s := range storages {
		mount := utils.FixAndCleanPath(s.MountPath)
		if utils.IsSubPath(mount, targetPath) && len(mount) > bestLen {
			bestIdx = i
			bestLen = len(mount)
		}
	}
	return bestIdx
}

func countTotal(ctx context.Context) (uint64, bool) {
	counter, ok := instance.(searcher.Counter)
	if !ok {
		return 0, false
	}
	n, err := counter.Count(ctx)
	if err != nil || n < 0 {
		return 0, false
	}
	return uint64(n), true
}

func countByPrefix(ctx context.Context, prefix string) (uint64, bool) {
	counter, ok := instance.(searcher.Counter)
	if !ok {
		return 0, false
	}
	n, err := counter.CountByPrefix(ctx, prefix)
	if err != nil || n < 0 {
		return 0, false
	}
	return uint64(n), true
}

func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	copied := *t
	return &copied
}

func truncateRunes(s string, limit int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "..."
}
