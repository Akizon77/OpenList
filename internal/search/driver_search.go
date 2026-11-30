package search

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/search/searcher"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	log "github.com/sirupsen/logrus"
)

const (
	driverSearchTimeout     = 10 * time.Second
	driverSearchConcurrency = 4
	driverSearchBatchSize   = 100
)

// HasDriverSearcher reports whether any working storage implements driver.Searcher.
func HasDriverSearcher() bool {
	for _, s := range op.GetAllStorages() {
		if isWorkingDriverSearcher(s) {
			return true
		}
	}
	return false
}

func isWorkingDriverSearcher(d driver.Driver) bool {
	if _, ok := d.(driver.Searcher); !ok {
		return false
	}
	s := d.GetStorage()
	return s.Status == op.WORK && !s.Disabled
}

type driverSearchTarget struct {
	mountPath string
	parent    string
	searcher  driver.Searcher
}

// findOwnerMount returns the deepest mount path containing p, or "" if none matches.
func findOwnerMount(mounts map[string]struct{}, p string) string {
	for {
		if _, ok := mounts[p]; ok {
			return p
		}
		if p == "/" {
			return ""
		}
		p = path.Dir(p)
	}
}

func matchDriverSearches(storages []driver.Driver, parent string) ([]driverSearchTarget, map[string]struct{}) {
	allMounts := make(map[string]struct{}, len(storages))
	searchers := make(map[string]driver.Driver)

	for _, d := range storages {
		if d.GetStorage().Disabled {
			continue
		}
		rawMountPath := d.GetStorage().MountPath
		mountPath := utils.FixAndCleanPath(utils.GetActualMountPath(rawMountPath))
		allMounts[mountPath] = struct{}{}

		if !isWorkingDriverSearcher(d) {
			continue
		}
		// Pick a stable replica for balanced mounts so pagination stays consistent across pages.
		if existing, ok := searchers[mountPath]; !ok || rawMountPath < existing.GetStorage().MountPath {
			searchers[mountPath] = d
		}
	}

	ownerMount := findOwnerMount(allMounts, parent)
	var targets []driverSearchTarget
	for mountPath, d := range searchers {
		switch {
		case mountPath == ownerMount:
			relParent := utils.FixAndCleanPath(strings.TrimPrefix(parent, mountPath))
			targets = append(targets, driverSearchTarget{
				mountPath: mountPath,
				parent:    relParent,
				searcher:  d.(driver.Searcher),
			})
		case utils.IsSubPath(parent, mountPath):
			targets = append(targets, driverSearchTarget{
				mountPath: mountPath,
				parent:    "/",
				searcher:  d.(driver.Searcher),
			})
		}
	}
	slices.SortFunc(targets, func(a, b driverSearchTarget) int {
		return strings.Compare(a.mountPath, b.mountPath)
	})
	return targets, allMounts
}

type searchTask struct {
	name    string
	isLocal bool
	run     func(ctx context.Context) ([]model.SearchNode, int64, error)
}

type searchSourceResult struct {
	name  string
	nodes []model.SearchNode
	total int64
	err   error
}

func searchWithDrivers(ctx context.Context, req model.SearchReq, filter searcher.Filter) ([]model.SearchNode, int64, error) {
	local := instance
	parent := utils.FixAndCleanPath(req.Parent)
	targets, allMounts := matchDriverSearches(op.GetAllStorages(), parent)
	if len(targets) == 0 {
		return searchLocalFiltered(ctx, local, req, filter)
	}
	if err := req.Validate(); err != nil {
		return nil, 0, err
	}

	req.Parent = parent
	// Fetch the first Page*PerPage visible hits from each source so we can
	// deduplicate and slice the requested page accurately across merged sources.
	end := req.Page * req.PerPage
	searchCtx, cancel := context.WithTimeout(ctx, driverSearchTimeout)
	defer cancel()

	// Serialize the caller's filter so concurrent sources remain safe with stateful filters.
	var filterMu sync.Mutex
	checkFilter := func(node model.SearchNode) bool {
		if filter == nil {
			return true
		}
		filterMu.Lock()
		defer filterMu.Unlock()
		return filter(node)
	}

	tasks := make([]searchTask, 0, len(targets)+1)
	for _, target := range targets {
		tasks = append(tasks, searchTask{
			name: target.mountPath,
			run: func(ctx context.Context) ([]model.SearchNode, int64, error) {
				return searchDriverPrefix(ctx, target, allMounts, req, end, checkFilter)
			},
		})
	}
	if local != nil {
		tasks = append(tasks, searchTask{
			name:    "local index",
			isLocal: true,
			run: func(ctx context.Context) ([]model.SearchNode, int64, error) {
				localReq := req
				localReq.Page = 1
				localReq.PerPage = end
				return searchLocalFiltered(ctx, local, localReq, checkFilter)
			},
		})
	}

	results := runSearchTasks(searchCtx, tasks)
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	return mergeSearchResults(results, req.Page, req.PerPage)
}

func runSearchTasks(ctx context.Context, tasks []searchTask) []searchSourceResult {
	type indexedResult struct {
		index  int
		result searchSourceResult
	}
	done := make(chan indexedResult, len(tasks))
	sem := make(chan struct{}, driverSearchConcurrency)

	for i, task := range tasks {
		go func() {
			if !task.isLocal {
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
			}
			nodes, total, err := task.run(ctx)
			done <- indexedResult{
				index: i,
				result: searchSourceResult{
					name:  task.name,
					nodes: nodes,
					total: total,
					err:   err,
				},
			}
		}()
	}

	results := make([]searchSourceResult, len(tasks))
	completed := make([]bool, len(tasks))
	for range len(tasks) {
		select {
		case item := <-done:
			results[item.index] = item.result
			completed[item.index] = true
		case <-ctx.Done():
			for i, ok := range completed {
				if !ok {
					results[i] = searchSourceResult{
						name: tasks[i].name,
						err:  ctx.Err(),
					}
				}
			}
			return results
		}
	}
	return results
}

func mergeSearchResults(results []searchSourceResult, page, perPage int) ([]model.SearchNode, int64, error) {
	var (
		merged    []model.SearchNode
		remaining int64
		failures  []error
	)
	seen := make(map[string]struct{})

	for _, res := range results {
		if res.err != nil {
			log.WithError(res.err).Warnf("search source %q failed", res.name)
			failures = append(failures, res.err)
			continue
		}
		for _, node := range res.nodes {
			key := path.Join(node.Parent, node.Name)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			merged = append(merged, node)
		}
		if fetched := int64(len(res.nodes)); res.total > fetched {
			remaining += res.total - fetched
		}
	}
	if len(failures) == len(results) {
		return nil, 0, errors.Join(failures...)
	}

	// Unfetched hits are an estimate since later pages may contain duplicates or hidden items.
	total := int64(len(merged)) + remaining
	start := (page - 1) * perPage
	if start >= len(merged) {
		return nil, total, nil
	}
	return merged[start:min(start+perPage, len(merged))], total, nil
}

func searchDriverPrefix(
	ctx context.Context,
	target driverSearchTarget,
	allMounts map[string]struct{},
	req model.SearchReq,
	limit int,
	filter searcher.Filter,
) ([]model.SearchNode, int64, error) {
	args := driver.DriverSearchArgs{
		Parent:   target.parent,
		Keywords: req.Keywords,
		Scope:    req.Scope,
		Page:     1,
		PerPage:  min(limit, driverSearchBatchSize),
	}

	var matched []model.SearchNode
	for ; ; args.Page++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		nodes, total, err := target.searcher.Search(ctx, args)
		if err != nil {
			return nil, 0, err
		}
		if len(nodes) == 0 {
			return matched, int64(len(matched)), nil
		}

		for _, node := range nodes {
			if node.Name == "" {
				continue
			}
			node.Parent = path.Join(target.mountPath, utils.FixAndCleanPath(node.Parent))
			nodePath := path.Join(node.Parent, node.Name)
			if findOwnerMount(allMounts, nodePath) != target.mountPath {
				continue
			}
			if !utils.IsSubPath(req.Parent, node.Parent) || !matchesScope(req.Scope, node.IsDir) {
				continue
			}
			if filter != nil && !filter(node) {
				continue
			}
			matched = append(matched, node)
		}

		fetched := int64(args.Page-1)*int64(args.PerPage) + int64(len(nodes))
		remaining := max(total-fetched, 0)
		if remaining == 0 || len(matched) >= limit {
			return matched, int64(len(matched)) + remaining, nil
		}
	}
}

func matchesScope(scope int, isDir bool) bool {
	switch scope {
	case 1:
		return isDir
	case 2:
		return !isDir
	default:
		return true
	}
}
