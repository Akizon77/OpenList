package emby

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

func (d *Emby) Search(ctx context.Context, args driver.DriverSearchArgs) ([]model.SearchNode, int64, error) {
	if args.Page < 1 || args.PerPage < 1 {
		return nil, 0, fmt.Errorf("invalid emby search page: page=%d per_page=%d", args.Page, args.PerPage)
	}

	args.Parent = utils.FixAndCleanPath(args.Parent)
	if args.Parent == ResumePath {
		return d.searchResume(ctx, args)
	}

	parentID, err := d.resolveSearchParentID(ctx, args.Parent)
	if err != nil {
		return nil, 0, err
	}

	items, total, err := d.getSearchPage(ctx, parentID, args)
	if err != nil {
		return nil, 0, err
	}
	if len(items) == 0 {
		return nil, total, nil
	}

	resolver, err := d.newSearchResolver(ctx, args.Parent, parentID)
	if err != nil {
		return nil, 0, err
	}

	nodes := make([]model.SearchNode, 0, len(items))
	for _, item := range items {
		id := strings.TrimSpace(item.ID)
		if id == "" || id == parentID {
			continue
		}

		parent := "/"
		if view, ok := resolver.views[id]; ok {
			item = view
		} else {
			parent, err = resolver.resolveParent(ctx, item, id)
			if err != nil {
				return nil, 0, err
			}
		}
		if parent == "" {
			continue
		}

		name := embySearchName(item)
		if name == "" {
			continue
		}
		if item.IsFolder {
			resolver.parentPaths[id] = path.Join(parent, name)
		}
		nodes = append(nodes, embySearchNode(parent, name, item))
	}

	skipped := int64(len(items) - len(nodes))
	return nodes, max(total-skipped, int64(len(nodes))), nil
}

func (d *Emby) resolveSearchParentID(ctx context.Context, parent string) (string, error) {
	if parent == "/" {
		return strings.TrimSpace(d.RootFolderID), nil
	}
	// Skip listing hooks so resolving a subfolder does not trigger index updates.
	getCtx := context.WithValue(ctx, conf.SkipHookKey, struct{}{})
	obj, err := op.Get(getCtx, d, parent, true)
	if err != nil {
		return "", err
	}
	if !obj.IsDir() {
		return "", errs.NotFolder
	}
	parentID := strings.TrimSpace(obj.GetID())
	if parentID == "" {
		return "", fmt.Errorf("emby folder %q has no id", parent)
	}
	return parentID, nil
}

func (d *Emby) getSearchPage(ctx context.Context, parentID string, args driver.DriverSearchArgs) ([]embyItem, int64, error) {
	start := (args.Page - 1) * args.PerPage
	query := url.Values{
		"SearchTerm":             {strings.TrimSpace(args.Keywords)},
		"Recursive":              {"true"},
		"Fields":                 {embyItemFields + ",ParentId"},
		"StartIndex":             {strconv.Itoa(start)},
		"Limit":                  {strconv.Itoa(args.PerPage)},
		"EnableTotalRecordCount": {"true"},
	}
	if parentID != "" {
		query.Set("ParentId", parentID)
	}
	switch args.Scope {
	case 1:
		query.Set("IsFolder", "true")
	case 2:
		query.Set("IsFolder", "false")
	}

	_, userID := d.auth()
	var resp listResp
	if err := d.getJSON(ctx, "/Users/"+userID+"/Items", query, &resp, "search"); err != nil {
		return nil, 0, err
	}
	if resp.TotalRecordCount == nil || *resp.TotalRecordCount < 0 {
		return nil, 0, fmt.Errorf("emby search response has invalid total record count")
	}
	return resp.Items, int64(*resp.TotalRecordCount), nil
}

type embySearchResolver struct {
	driver       *Emby
	parentPaths  map[string]string
	views        map[string]embyItem
	viewRoots    map[string]bool
	viewChildren map[string]map[string]struct{}
	resolving    map[string]bool
}

func (d *Emby) newSearchResolver(ctx context.Context, parent, parentID string) (*embySearchResolver, error) {
	r := &embySearchResolver{
		driver:       d,
		parentPaths:  make(map[string]string),
		views:        make(map[string]embyItem),
		viewRoots:    make(map[string]bool),
		viewChildren: make(map[string]map[string]struct{}),
		resolving:    make(map[string]bool),
	}
	if parentID != "" {
		r.parentPaths[parentID] = parent
		// Searching directly inside a top-level View (e.g. /剧集 (ID297035)) still
		// encounters CollectionFolder flattening and virtual ParentId responses.
		if strings.TrimSpace(d.RootFolderID) == "" && parent != "/" && path.Dir(parent) == "/" {
			r.viewRoots[parentID] = true
		}
		return r, nil
	}

	// Default mounts list Views at the root; preload them to anchor ancestor paths.
	libraries, err := d.getViews(ctx)
	if err != nil {
		return nil, err
	}
	for _, view := range libraries {
		name := embySearchName(view)
		if name == "" {
			continue
		}
		id := strings.TrimSpace(view.ID)
		r.parentPaths[id] = path.Join("/", name)
		r.views[id] = view
		r.viewRoots[id] = true
	}
	return r, nil
}

func (r *embySearchResolver) directChildren(ctx context.Context, viewID string) (map[string]struct{}, error) {
	if ids, ok := r.viewChildren[viewID]; ok {
		return ids, nil
	}
	viewPath := r.parentPaths[viewID]
	if r.driver.Status == op.WORK && viewPath != "" {
		getCtx := context.WithValue(ctx, conf.SkipHookKey, struct{}{})
		if objs, err := op.List(getCtx, r.driver, viewPath, model.ListArgs{}); err == nil {
			ids := make(map[string]struct{}, len(objs))
			for _, obj := range objs {
				if cid := strings.TrimSpace(obj.GetID()); cid != "" {
					ids[cid] = struct{}{}
				}
			}
			r.viewChildren[viewID] = ids
			return ids, nil
		}
	}
	items, err := r.driver.getItems(ctx, viewID)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]struct{}, len(items))
	for _, it := range items {
		if cid := strings.TrimSpace(it.ID); cid != "" {
			ids[cid] = struct{}{}
		}
	}
	r.viewChildren[viewID] = ids
	return ids, nil
}

func (r *embySearchResolver) resolveParent(ctx context.Context, item embyItem, id string) (string, error) {
	pid := strings.TrimSpace(item.ParentID)
	if parent, ok := r.parentPaths[pid]; ok {
		if !r.viewRoots[pid] {
			return parent, nil
		}
		// Emby recursive search frequently returns the top-level CollectionFolder
		// as ParentId even for deeply nested items; verify direct membership first.
		directIDs, err := r.directChildren(ctx, pid)
		if err != nil {
			return "", err
		}
		if _, isDirect := directIDs[id]; isDirect {
			return parent, nil
		}
	}

	if r.resolving[id] {
		return "", nil
	}
	r.resolving[id] = true
	defer delete(r.resolving, id)

	_, userID := r.driver.auth()
	var ancestors []embyItem
	endpoint := "/Items/" + url.PathEscape(id) + "/Ancestors"
	if err := r.driver.getJSON(ctx, endpoint, url.Values{"UserId": {userID}}, &ancestors, "search ancestors"); err != nil {
		return "", err
	}

	// Ancestors come nearest-first. Find the first known anchor and walk back down,
	// caching each directory so siblings avoid repeated /Ancestors requests.
	for i, ancestor := range ancestors {
		ancID := strings.TrimSpace(ancestor.ID)
		parent, ok := r.parentPaths[ancID]
		if !ok {
			continue
		}
		isView := r.viewRoots[ancID] || strings.EqualFold(strings.TrimSpace(ancestor.Type), "CollectionFolder")
		if !isView {
			return r.appendAncestors(parent, ancestors, i-1), nil
		}

		directIDs, err := r.directChildren(ctx, ancID)
		if err != nil {
			return "", err
		}
		if _, isDirect := directIDs[id]; isDirect {
			return parent, nil
		}

		// Emby flattens physical library root folders directly below a CollectionFolder
		// when listing that view; start at the first ancestor actually listed under ancID.
		for k := i - 1; k >= 0; k-- {
			if _, isDirect := directIDs[strings.TrimSpace(ancestors[k].ID)]; isDirect {
				return r.appendAncestors(parent, ancestors, k), nil
			}
		}

		// For Episodes/Seasons, Emby's /Ancestors often jumps from Series directly to
		// CollectionFolder, omitting physical folders above Series. Resolve that top
		// ancestor's own /Ancestors chain to recover the real browsable prefix.
		if i > 0 {
			top := ancestors[i-1]
			topID := strings.TrimSpace(top.ID)
			if topID != "" && topID != id {
				topParent, err := r.resolveParent(ctx, embyItem{ID: topID}, topID)
				if err != nil {
					return "", err
				}
				if topParent != "" {
					top.IsFolder = true
					topName := embySearchName(top)
					if topName == "" {
						return "", nil
					}
					topPath := path.Join(topParent, topName)
					r.parentPaths[topID] = topPath
					return r.appendAncestors(topPath, ancestors, i-2), nil
				}
			}
		}
		return "", nil
	}
	return "", nil
}

func (r *embySearchResolver) appendAncestors(parent string, ancestors []embyItem, from int) string {
	for j := from; j >= 0; j-- {
		dir := ancestors[j]
		dir.IsFolder = true
		name := embySearchName(dir)
		if name == "" {
			return ""
		}
		parent = path.Join(parent, name)
		r.parentPaths[strings.TrimSpace(dir.ID)] = parent
	}
	return parent
}

func (d *Emby) searchResume(ctx context.Context, args driver.DriverSearchArgs) ([]model.SearchNode, int64, error) {
	items, err := d.resumeEntries(ctx, args.Scope != 1)
	if err != nil {
		return nil, 0, err
	}

	keywords := strings.Fields(strings.ToLower(args.Keywords))
	matched := make([]model.SearchNode, 0, len(items))
	for _, item := range items {
		if (args.Scope == 1 && !item.IsFolder) || (args.Scope == 2 && item.IsFolder) {
			continue
		}
		name := embySearchName(item)
		if name == "" || !containsAllKeywords(name, keywords) {
			continue
		}
		matched = append(matched, embySearchNode(args.Parent, name, item))
	}

	total := int64(len(matched))
	start := (args.Page - 1) * args.PerPage
	if start >= len(matched) {
		return nil, total, nil
	}
	return matched[start:min(start+args.PerPage, len(matched))], total, nil
}

func containsAllKeywords(text string, lowerKeywords []string) bool {
	lower := strings.ToLower(text)
	for _, kw := range lowerKeywords {
		if !strings.Contains(lower, kw) {
			return false
		}
	}
	return true
}

func embySearchName(item embyItem) string {
	if strings.TrimSpace(item.ID) == "" {
		return ""
	}
	// Match op.List, which applies conf.FilenameCharMap via model.WrapObjsName.
	return utils.MappingName(formatItemDisplayName(item))
}

func embySearchNode(parent, name string, item embyItem) model.SearchNode {
	node := model.SearchNode{
		Parent: parent,
		Name:   name,
		IsDir:  item.IsFolder,
		Size:   embyItemSize(item),
	}
	if node.IsDir {
		node.Size = 0
	}
	return node
}

var _ driver.Searcher = (*Emby)(nil)
