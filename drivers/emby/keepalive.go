package emby

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strconv"
	"strings"
	"time"

	ka "github.com/OpenListTeam/OpenList/v4/internal/keepalive"
)

const (
	keepaliveHistoryPageSize        = 100
	keepaliveHistoryMaxPages        = 10
	keepaliveSampleSize             = 60
	keepaliveMaxSamplePages         = 4
	keepaliveMaxProbes              = 16
	keepaliveMaxAncestorHops        = 32
	keepaliveMinPlausibleVideoBytes = 64 * 1024
	keepaliveHistoryFields          = "Type,MediaType,UserData,RunTimeTicks"
	keepalivePickFields             = "Type,MediaType,Size,MediaSources,RunTimeTicks,UserData,Path,SeriesName,IndexNumber,ParentIndexNumber"
	keepaliveVerifyFields           = "Type,MediaType,UserData,MediaSources,RunTimeTicks"
)

var _ ka.Provider = (*Emby)(nil)

// KeepaliveAccount returns a secret-free account key derived from the normalized
// Emby server URL and the authenticated user ID.
func (d *Emby) KeepaliveAccount() string {
	_, userID := d.auth()
	userID = strings.TrimSpace(userID)
	base := strings.TrimRight(strings.TrimSpace(d.URL), "/")
	if u, err := url.Parse(base); err == nil && u.Scheme != "" && u.Host != "" {
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		u.Scheme = strings.ToLower(u.Scheme)
		u.Host = strings.ToLower(u.Host)
		u.Path = strings.TrimRight(u.Path, "/")
		base = u.String()
	}
	if base == "" || userID == "" {
		return ""
	}
	return base + "|" + userID
}

// KeepaliveHistory returns the latest reliable completed movie or episode playback
// timestamp within the mounted root, skipping in-progress items and missing dates.
func (d *Emby) KeepaliveHistory(ctx context.Context) (time.Time, error) {
	_, userID := d.auth()
	if strings.TrimSpace(userID) == "" {
		return time.Time{}, fmt.Errorf("%w: missing emby user id", ka.ErrAuth)
	}
	endpoint := "/Users/" + url.PathEscape(userID) + "/Items"
	rootID := strings.TrimSpace(d.RootFolderID)

	var latest time.Time
	for pageIdx := 0; pageIdx < keepaliveHistoryMaxPages; pageIdx++ {
		if err := ctx.Err(); err != nil {
			return time.Time{}, err
		}
		query := url.Values{
			"Recursive":        {"true"},
			"IncludeItemTypes": {"Movie,Episode"},
			"MediaTypes":       {"Video"},
			"IsPlayed":         {"true"},
			"SortBy":           {"DatePlayed"},
			"SortOrder":        {"Descending"},
			"Fields":           {keepaliveHistoryFields},
			"EnableImages":     {"false"},
			"EnableUserData":   {"true"},
			"StartIndex":       {strconv.Itoa(pageIdx * keepaliveHistoryPageSize)},
			"Limit":            {strconv.Itoa(keepaliveHistoryPageSize)},
		}
		if rootID != "" {
			query.Set("ParentId", rootID)
		}

		var page listResp
		if err := d.keepaliveGetJSON(ctx, endpoint, query, &page, "keepalive history"); err != nil {
			return time.Time{}, err
		}
		if page.TotalRecordCount == nil {
			return time.Time{}, fmt.Errorf("emby keepalive history response missing total record count")
		}
		for _, it := range page.Items {
			if playedAt, ok := reliableCompletedTime(it); ok && playedAt.After(latest) {
				latest = playedAt
			}
		}
		if !latest.IsZero() {
			return latest, nil
		}
		nextStart := pageIdx*keepaliveHistoryPageSize + len(page.Items)
		if len(page.Items) == 0 || nextStart >= *page.TotalRecordCount {
			break
		}
	}
	return latest, nil
}

func reliableCompletedTime(it embyItem) (time.Time, bool) {
	if it.IsFolder || !isKeepaliveItemType(it.Type) {
		return time.Time{}, false
	}
	if !it.UserData.Played || it.UserData.PlaybackPositionTicks > 0 {
		return time.Time{}, false
	}
	return parseEmbyTime(it.UserData.LastPlayedDate)
}

func isKeepaliveItemType(itemType string) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "movie", "episode":
		return true
	default:
		return false
	}
}

// KeepalivePick randomly samples eligible movies/episodes within the mount root
// (or cfg.FolderID verified to be under root), preferring small, short, watched
// items while avoiding recent and in-progress items and unknown durations/sizes.
func (d *Emby) KeepalivePick(ctx context.Context, cfg ka.Config, recent []string) (ka.Video, error) {
	token, userID := d.auth()
	if strings.TrimSpace(token) == "" || strings.TrimSpace(userID) == "" {
		return ka.Video{}, fmt.Errorf("%w: missing emby credentials", ka.ErrAuth)
	}
	if cfg.MinMinutes > 0 && cfg.MaxMinutes > 0 && cfg.MinMinutes > cfg.MaxMinutes {
		return ka.Video{}, fmt.Errorf("%w: invalid duration range %d..%d minutes", ka.ErrNoVideo, cfg.MinMinutes, cfg.MaxMinutes)
	}

	rootID := strings.TrimSpace(d.RootFolderID)
	scopeID := strings.TrimSpace(cfg.FolderID)
	if scopeID != "" {
		if err := d.verifyFolderUnderRoot(ctx, rootID, scopeID); err != nil {
			return ka.Video{}, err
		}
	} else {
		scopeID = rootID
	}

	minTicks := int64(0)
	if cfg.MinMinutes > 0 {
		minTicks = int64(cfg.MinMinutes) * 60 * ticksPerSecond
	}
	maxTicks := int64(0)
	if cfg.MaxMinutes > 0 {
		maxTicks = int64(cfg.MaxMinutes) * 60 * ticksPerSecond
	}
	maxBytes := int64(0)
	if cfg.MaxMB > 0 {
		maxBytes = int64(cfg.MaxMB) * 1024 * 1024
	}

	recentSet := make(map[string]struct{}, len(recent))
	for _, id := range recent {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			recentSet[trimmed] = struct{}{}
		}
	}

	probesLeft := keepaliveMaxProbes
	seenItems := make(map[string]struct{})
	seenRecentItems := make(map[string]struct{})

	type pickPass struct {
		onlyPlayed  bool
		allowRecent bool
	}
	var passes []pickPass
	if cfg.PreferPlayed {
		passes = append(passes, pickPass{true, false}, pickPass{false, false})
		if len(recentSet) > 0 {
			passes = append(passes, pickPass{true, true}, pickPass{false, true})
		}
	} else {
		passes = append(passes, pickPass{false, false})
		if len(recentSet) > 0 {
			passes = append(passes, pickPass{false, true})
		}
	}

	for _, p := range passes {
		seen := seenItems
		if p.allowRecent {
			seen = seenRecentItems
		}
		video, found, err := d.pickFromScope(ctx, userID, scopeID, p.onlyPlayed, cfg.PreferPlayed, p.allowRecent, minTicks, maxTicks, maxBytes, recentSet, seen, &probesLeft)
		if err != nil {
			return ka.Video{}, err
		}
		if found {
			return video, nil
		}
		if probesLeft <= 0 {
			break
		}
	}
	return ka.Video{}, ka.ErrNoVideo
}

func (d *Emby) pickFromScope(
	ctx context.Context,
	userID, scopeID string,
	onlyPlayed, preferPlayed, allowRecent bool,
	minTicks, maxTicks, maxBytes int64,
	recentSet, seenItems map[string]struct{},
	probesLeft *int,
) (ka.Video, bool, error) {
	endpoint := "/Users/" + url.PathEscape(userID) + "/Items"
	visitedStarts := make(map[int]struct{})
	startIndex := 0
	total := -1

	for pageNum := 0; pageNum < keepaliveMaxSamplePages && *probesLeft > 0; pageNum++ {
		if err := ctx.Err(); err != nil {
			return ka.Video{}, false, err
		}
		if _, dup := visitedStarts[startIndex]; dup {
			break
		}
		visitedStarts[startIndex] = struct{}{}

		query := url.Values{
			"Recursive":        {"true"},
			"IncludeItemTypes": {"Movie,Episode"},
			"MediaTypes":       {"Video"},
			"IsFolder":         {"false"},
			"SortBy":           {"Random"},
			"Fields":           {keepalivePickFields},
			"EnableImages":     {"false"},
			"EnableUserData":   {"true"},
			"StartIndex":       {strconv.Itoa(startIndex)},
			"Limit":            {strconv.Itoa(keepaliveSampleSize)},
		}
		if scopeID != "" {
			query.Set("ParentId", scopeID)
		}
		if onlyPlayed {
			query.Set("IsPlayed", "true")
		}

		var page listResp
		if err := d.keepaliveGetJSON(ctx, endpoint, query, &page, "keepalive sample"); err != nil {
			return ka.Video{}, false, err
		}
		if page.TotalRecordCount == nil {
			return ka.Video{}, false, fmt.Errorf("emby keepalive sample missing total record count")
		}
		total = *page.TotalRecordCount
		if len(page.Items) == 0 {
			break
		}

		candidates := make([]embyItem, 0, len(page.Items))
		for _, it := range page.Items {
			id := strings.TrimSpace(it.ID)
			if id == "" || it.IsFolder {
				continue
			}
			if _, ok := seenItems[id]; ok {
				continue
			}
			if !allowRecent {
				if _, isRecent := recentSet[id]; isRecent {
					continue
				}
			}
			seenItems[id] = struct{}{}
			if !isKeepaliveCandidate(it, minTicks, maxTicks, maxBytes) {
				continue
			}
			candidates = append(candidates, it)
		}

		ordered := weightedSampleOrder(candidates, preferPlayed)
		for _, cand := range ordered {
			if *probesLeft <= 0 {
				break
			}
			video, ok, err := d.validateKeepaliveCandidate(ctx, strings.TrimSpace(cand.ID), minTicks, maxTicks, maxBytes, probesLeft)
			if err != nil {
				return ka.Video{}, false, err
			}
			if ok {
				return video, true, nil
			}
		}

		if total <= keepaliveSampleSize {
			break
		}
		nextStart := pickNextStartIndex(total, keepaliveSampleSize, visitedStarts)
		if nextStart < 0 {
			break
		}
		startIndex = nextStart
	}

	return ka.Video{}, false, nil
}

func pickNextStartIndex(total, pageSize int, visited map[int]struct{}) int {
	maxStart := total - pageSize
	if maxStart <= 0 {
		return -1
	}
	for range 8 {
		n := rand.IntN(maxStart + 1)
		if _, dup := visited[n]; !dup {
			return n
		}
	}
	for step := pageSize; step < total; step += pageSize {
		if _, dup := visited[step]; !dup {
			return step
		}
	}
	return -1
}

func isKeepaliveCandidate(it embyItem, minTicks, maxTicks, maxBytes int64) bool {
	if !isKeepaliveItemType(it.Type) {
		return false
	}
	if mt := strings.TrimSpace(it.MediaType); mt != "" && !strings.EqualFold(mt, "Video") {
		return false
	}
	if it.UserData.PlaybackPositionTicks > 0 {
		return false
	}
	if len(it.MediaSources) > 0 {
		_, _, _, ok := selectKeepaliveSource(it, minTicks, maxTicks, maxBytes)
		return ok
	}
	// MediaSources omitted in list response; check item-level duration/size if present.
	if it.RunTimeTicks > 0 {
		if minTicks > 0 && it.RunTimeTicks < minTicks {
			return false
		}
		if maxTicks > 0 && it.RunTimeTicks > maxTicks {
			return false
		}
	}
	if it.Size > 0 && maxBytes > 0 && it.Size > maxBytes {
		return false
	}
	return true
}

func isKeepaliveRemoteOrStrm(item embyItem, source *embyMediaSource) bool {
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(item.Path)), ".strm") {
		return true
	}
	if source == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(source.Protocol), "Http") {
		return true
	}
	srcPath := strings.ToLower(strings.TrimSpace(source.Path))
	return strings.HasSuffix(srcPath, ".strm") ||
		strings.HasPrefix(srcPath, "http://") ||
		strings.HasPrefix(srcPath, "https://")
}

func keepaliveKnownSize(item embyItem, source embyMediaSource) int64 {
	remoteOrStrm := isKeepaliveRemoteOrStrm(item, &source)
	if source.Size > 0 {
		if !remoteOrStrm || source.Size >= keepaliveMinPlausibleVideoBytes {
			return source.Size
		}
		return 0
	}
	if len(item.MediaSources) == 1 && !remoteOrStrm && item.Size >= keepaliveMinPlausibleVideoBytes {
		return item.Size
	}
	return 0
}

func selectKeepaliveSource(item embyItem, minTicks, maxTicks, maxBytes int64) (*embyMediaSource, int64, int64, bool) {
	var best *embyMediaSource
	var bestTicks, bestSize int64
	bestDirect := false

	for i := range item.MediaSources {
		src := &item.MediaSources[i]
		if strings.TrimSpace(src.ID) == "" {
			continue
		}
		ticks := src.RunTimeTicks
		if ticks <= 0 {
			ticks = item.RunTimeTicks
		}
		if ticks <= 0 {
			continue
		}
		if minTicks > 0 && ticks < minTicks {
			continue
		}
		if maxTicks > 0 && ticks > maxTicks {
			continue
		}
		size := keepaliveKnownSize(item, *src)
		if size > 0 && maxBytes > 0 && size > maxBytes {
			continue
		}
		direct := src.SupportsDirectPlay || src.SupportsDirectStream
		if best == nil || isBetterKeepaliveSource(direct, size, ticks, bestDirect, bestSize, bestTicks) {
			best = src
			bestTicks = ticks
			bestSize = size
			bestDirect = direct
		}
	}
	if best == nil {
		return nil, 0, 0, false
	}
	return best, bestTicks, bestSize, true
}

func isBetterKeepaliveSource(direct bool, size, ticks int64, bestDirect bool, bestSize, bestTicks int64) bool {
	if direct != bestDirect {
		return direct
	}
	// Prefer sources with known smaller size over unknown or larger sizes.
	if (size > 0) != (bestSize > 0) {
		return size > 0
	}
	if size > 0 && bestSize > 0 && size != bestSize {
		return size < bestSize
	}
	return ticks < bestTicks
}

func candidateWeight(it embyItem, preferPlayed bool) float64 {
	w := 1.0
	if it.UserData.Played {
		if preferPlayed {
			w *= 8.0
		} else {
			w *= 1.5
		}
	}
	ticks := it.RunTimeTicks
	size := int64(0)
	if len(it.MediaSources) > 0 {
		if src, srcTicks, srcSize, ok := selectKeepaliveSource(it, 0, 0, 0); ok && src != nil {
			ticks = srcTicks
			size = srcSize
		}
	} else if it.Size >= keepaliveMinPlausibleVideoBytes && !isKeepaliveRemoteOrStrm(it, nil) {
		size = it.Size
	}
	if ticks > 0 {
		minutes := float64(ticks) / float64(60*ticksPerSecond)
		w /= 1.0 + minutes/5.0
	} else {
		w *= 0.5
	}
	if size > 0 {
		mb := float64(size) / (1024 * 1024)
		w /= 1.0 + mb/50.0
	} else {
		w *= 0.5
	}
	if w <= 0 {
		return 0.001
	}
	return w
}

func weightedSampleOrder(items []embyItem, preferPlayed bool) []embyItem {
	n := len(items)
	if n <= 1 {
		return items
	}
	type weighted struct {
		item   embyItem
		weight float64
	}
	pool := make([]weighted, n)
	totalWeight := 0.0
	for i, it := range items {
		w := candidateWeight(it, preferPlayed)
		pool[i] = weighted{item: it, weight: w}
		totalWeight += w
	}
	// Random shuffle before weighted draws keeps exact ties uniform.
	rand.Shuffle(len(pool), func(i, j int) {
		pool[i], pool[j] = pool[j], pool[i]
	})

	ordered := make([]embyItem, 0, n)
	for len(pool) > 0 {
		target := rand.Float64() * totalWeight
		chosen := len(pool) - 1
		acc := 0.0
		for i, entry := range pool {
			acc += entry.weight
			if target <= acc {
				chosen = i
				break
			}
		}
		picked := pool[chosen]
		ordered = append(ordered, picked.item)
		totalWeight -= picked.weight
		if totalWeight < 0 {
			totalWeight = 0
		}
		last := len(pool) - 1
		pool[chosen] = pool[last]
		pool = pool[:last]
	}
	return ordered
}

func (d *Emby) validateKeepaliveCandidate(
	ctx context.Context,
	itemID string,
	minTicks, maxTicks, maxBytes int64,
	probesLeft *int,
) (ka.Video, bool, error) {
	detail, err := d.keepaliveGetItemDetail(ctx, itemID, keepalivePickFields)
	if err != nil {
		if errors.Is(err, ka.ErrMedia) {
			return ka.Video{}, false, nil
		}
		return ka.Video{}, false, err
	}
	if detail.IsFolder || !isKeepaliveItemType(detail.Type) {
		return ka.Video{}, false, nil
	}
	if mt := strings.TrimSpace(detail.MediaType); mt != "" && !strings.EqualFold(mt, "Video") {
		return ka.Video{}, false, nil
	}
	if detail.UserData.PlaybackPositionTicks > 0 {
		return ka.Video{}, false, nil
	}
	source, ticks, size, ok := selectKeepaliveSource(*detail, minTicks, maxTicks, maxBytes)
	if !ok {
		return ka.Video{}, false, nil
	}
	if size <= 0 {
		if *probesLeft <= 0 {
			return ka.Video{}, false, nil
		}
		*probesLeft--
		probedSize, probeErr := d.probeStreamSize(ctx, itemID, detail.MediaType, *source)
		if probeErr != nil {
			if errors.Is(probeErr, ka.ErrMedia) {
				return ka.Video{}, false, nil
			}
			var ra *ka.RetryAfterError
			if errors.Is(probeErr, ka.ErrAuth) || errors.As(probeErr, &ra) || ctx.Err() != nil {
				return ka.Video{}, false, probeErr
			}
			return ka.Video{}, false, nil
		}
		size = probedSize
	}
	if size <= 0 {
		return ka.Video{}, false, nil
	}
	if maxBytes > 0 && size > maxBytes {
		return ka.Video{}, false, nil
	}
	lastPlayed, _ := parseEmbyTime(detail.UserData.LastPlayedDate)
	id := strings.TrimSpace(detail.ID)
	if id == "" {
		id = itemID
	}
	return ka.Video{
		ID:         id,
		Name:       strings.TrimSpace(detail.Name),
		SourceID:   strings.TrimSpace(source.ID),
		Size:       size,
		Ticks:      ticks,
		LastPlayed: lastPlayed,
		PlayCount:  detail.UserData.PlayCount,
		Limit:      maxBytes,
	}, true, nil
}

func (d *Emby) verifyFolderUnderRoot(ctx context.Context, rootID, folderID string) error {
	folder, err := d.keepaliveGetItemDetail(ctx, folderID, "Type,ParentId")
	if err != nil {
		if errors.Is(err, ka.ErrMedia) {
			return fmt.Errorf("%w: keepalive folder %q not found", ka.ErrNoVideo, folderID)
		}
		return err
	}
	if !folder.IsFolder {
		return fmt.Errorf("%w: keepalive folder %q is not a folder", ka.ErrNoVideo, folderID)
	}
	if rootID == "" || folderID == rootID || strings.TrimSpace(folder.ParentID) == rootID {
		return nil
	}

	// Fast path: Emby Ancestors endpoint checks the entire chain in one call.
	_, userID := d.auth()
	var ancestors []embyItem
	ancErr := d.keepaliveGetJSON(ctx, "/Items/"+url.PathEscape(folderID)+"/Ancestors", url.Values{"UserId": {userID}}, &ancestors, "keepalive folder ancestors")
	if ancErr == nil {
		for _, anc := range ancestors {
			if strings.TrimSpace(anc.ID) == rootID {
				return nil
			}
		}
		if len(ancestors) > 0 {
			return fmt.Errorf("%w: keepalive folder %q is outside mount root %q", ka.ErrNoVideo, folderID, rootID)
		}
	} else {
		var ra *ka.RetryAfterError
		if errors.Is(ancErr, ka.ErrAuth) || errors.As(ancErr, &ra) || ctx.Err() != nil {
			return ancErr
		}
	}

	// Fallback: walk ParentId chain (handles servers/mocks without Ancestors).
	visited := map[string]struct{}{folderID: {}}
	curParent := strings.TrimSpace(folder.ParentID)
	for range keepaliveMaxAncestorHops {
		if curParent == "" {
			break
		}
		if curParent == rootID {
			return nil
		}
		if _, seen := visited[curParent]; seen {
			break
		}
		visited[curParent] = struct{}{}
		parent, pErr := d.keepaliveGetItemDetail(ctx, curParent, "Type,ParentId")
		if pErr != nil {
			if errors.Is(pErr, ka.ErrMedia) {
				break
			}
			return pErr
		}
		curParent = strings.TrimSpace(parent.ParentID)
	}
	return fmt.Errorf("%w: keepalive folder %q is outside mount root %q", ka.ErrNoVideo, folderID, rootID)
}

// KeepaliveVerify confirms that the video is now marked played and either its
// LastPlayedDate is strictly newer than the baseline or its PlayCount increased.
func (d *Emby) KeepaliveVerify(ctx context.Context, v ka.Video) (bool, error) {
	itemID := strings.TrimSpace(v.ID)
	if itemID == "" {
		return false, fmt.Errorf("%w: empty video id", ka.ErrMedia)
	}
	detail, err := d.keepaliveGetItemDetail(ctx, itemID, keepaliveVerifyFields)
	if err != nil {
		return false, err
	}
	if !detail.UserData.Played {
		return false, nil
	}
	if detail.UserData.PlayCount > v.PlayCount {
		return true, nil
	}
	if lastPlayed, ok := parseEmbyTime(detail.UserData.LastPlayedDate); ok && lastPlayed.After(v.LastPlayed) {
		return true, nil
	}
	return false, nil
}
