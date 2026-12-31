package danmaku

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// animekoEpisodeIDBase namespaces Bangumi.tv episode IDs used by Animeko above Bilibili
	// while remaining well within JavaScript's Number.MAX_SAFE_INTEGER (9_007_199_254_740_991).
	animekoEpisodeIDBase int64 = 20_000_000_000_000
	animekoEpisodeIDMax  int64 = 30_000_000_000_000
	animekoAnimeIDBase   int64 = 20_000_000_000_000

	defaultBangumiAPIBaseURL = "https://api.bgm.tv"

	animekoMetaTTL             = 6 * time.Hour
	maxAnimekoSubjectMatches   = 6
	animekoFetchWorkers        = 4
	animekoEpisodesPageLimit   = 100
	animekoEpisodesMaxPages    = 5
	animekoPoolPendingTimeout  = 10 * time.Second
	animekoPoolPendingMaxPolls = 3
)

var defaultAnimekoDanmakuBaseURLs = []string{
	"https://api.animeko.org",
	"https://danmaku-global.myani.org",
	"https://danmaku-cn.myani.org",
}

// AnimekoPublicConfig configures the public Animeko (Bangumi.tv + myani.org) danmaku provider.
type AnimekoPublicConfig struct {
	BangumiData          *BangumiDataStore
	BangumiDataURLs      []string
	BangumiAPIBaseURL    string
	DanmakuBaseURLs      []string
	DisableBangumiSearch bool
}

// AnimekoPublicClient resolves Bangumi.tv episode IDs via bangumi-data / api.bgm.tv
// and fetches public danmaku from Animeko's danmaku server.
type AnimekoPublicClient struct {
	cfg                AnimekoPublicConfig
	httpClient         *http.Client
	bangumiData        *BangumiDataStore
	episodeCache       *ttlCache[[]EpisodeCandidate]
	poolPendingTimeout time.Duration
	pendingRetryDelay  func(retryAfterSeconds int) time.Duration
}

// NewAnimekoPublicClient constructs an AnimekoPublicClient with sensible defaults.
func NewAnimekoPublicClient(cfg AnimekoPublicConfig, httpClient *http.Client) *AnimekoPublicClient {
	client := cloneHTTPClient(httpClient)
	store := cfg.BangumiData
	if store == nil {
		store = NewBangumiDataStore(cfg.BangumiDataURLs, client)
	}
	cfg.BangumiAPIBaseURL = strings.TrimRight(strings.TrimSpace(cfg.BangumiAPIBaseURL), "/")
	if cfg.BangumiAPIBaseURL == "" {
		cfg.BangumiAPIBaseURL = defaultBangumiAPIBaseURL
	}
	cfg.DanmakuBaseURLs = normalizeURLList(cfg.DanmakuBaseURLs, defaultAnimekoDanmakuBaseURLs, true)
	return &AnimekoPublicClient{
		cfg:                cfg,
		httpClient:         client,
		bangumiData:        store,
		episodeCache:       newTTLCache[[]EpisodeCandidate](512),
		poolPendingTimeout: animekoPoolPendingTimeout,
		pendingRetryDelay:  defaultAnimekoPendingDelay,
	}
}

func defaultAnimekoPendingDelay(retryAfterSeconds int) time.Duration {
	if retryAfterSeconds <= 0 {
		return 2 * time.Second
	}
	if retryAfterSeconds > 5 {
		retryAfterSeconds = 5
	}
	return time.Duration(retryAfterSeconds) * time.Second
}

// IsAnimekoEpisodeID reports whether episodeID belongs to the Animeko public provider namespace.
func IsAnimekoEpisodeID(episodeID int64) bool {
	return episodeID > animekoEpisodeIDBase && episodeID < animekoEpisodeIDMax
}

func encodeAnimekoEpisodeID(bgmEpID int64) (int64, bool) {
	if bgmEpID <= 0 || bgmEpID >= (animekoEpisodeIDMax-animekoEpisodeIDBase) {
		return 0, false
	}
	return animekoEpisodeIDBase + bgmEpID, true
}

func decodeAnimekoEpisodeID(episodeID int64) (int64, bool) {
	if !IsAnimekoEpisodeID(episodeID) {
		return 0, false
	}
	return episodeID - animekoEpisodeIDBase, true
}

func encodeAnimekoAnimeID(subjectID int64) int64 {
	if subjectID <= 0 {
		return 0
	}
	return animekoAnimeIDBase + subjectID
}

type animekoSubjectRef struct {
	subjectID    int64
	displayTitle string
	itemType     string
	aliases      []string
}

// SearchEpisodes searches shared bangumi-data and (if needed) Bangumi.tv's subject search API,
// returning AnimeCandidates whose episodes carry namespaced Bangumi.tv episode IDs.
func (c *AnimekoPublicClient) SearchEpisodes(ctx context.Context, query string) ([]AnimeCandidate, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}

	var firstErr error
	index, err := c.bangumiData.Load(ctx)
	if err != nil {
		firstErr = err
	} else if index != nil {
		matched := index.searchBangumi(query, maxAnimekoSubjectMatches)
		if len(matched) > 0 {
			refs := make([]animekoSubjectRef, 0, len(matched))
			for _, ent := range matched {
				refs = append(refs, animekoSubjectRef{
					subjectID:    ent.bangumiID,
					displayTitle: ent.displayTitle,
					itemType:     ent.itemType,
					aliases:      ent.aliases,
				})
			}
			candidates, resolveErr := c.resolveSubjects(ctx, refs)
			if len(candidates) > 0 {
				return candidates, nil
			}
			if resolveErr != nil && firstErr == nil {
				firstErr = resolveErr
			}
		}
	}

	if !c.cfg.DisableBangumiSearch {
		refs, searchErr := c.searchBangumiSubjects(ctx, query)
		if len(refs) > 0 {
			candidates, resolveErr := c.resolveSubjects(ctx, refs)
			if len(candidates) > 0 {
				return candidates, nil
			}
			if resolveErr != nil && firstErr == nil {
				firstErr = resolveErr
			}
		} else if searchErr != nil && firstErr == nil {
			firstErr = searchErr
		}
	}

	return nil, firstErr
}

// Comments fetches and merges public Animeko v2 danmaku pools (Ani community pool +
// server-cached Dandanplay pool) for a namespaced Bangumi.tv episode ID, falling back to
// the legacy v1 endpoint if v2 endpoints are unavailable.
func (c *AnimekoPublicClient) Comments(ctx context.Context, episodeID int64) (CommentsResult, error) {
	bgmEpID, ok := decodeAnimekoEpisodeID(episodeID)
	if !ok {
		return CommentsResult{}, fmt.Errorf("invalid animeko episode id")
	}

	var (
		aniRes animekoPoolFetchResult
		ddRes  animekoPoolFetchResult
		wg     sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		aniRes = c.fetchV2Pool(ctx, bgmEpID, "ani")
	}()
	go func() {
		defer wg.Done()
		ddRes = c.fetchV2Pool(ctx, bgmEpID, "dandanplay")
	}()
	wg.Wait()

	if aniRes.ok || ddRes.ok {
		partial := aniRes.partial || ddRes.partial || !aniRes.ok || !ddRes.ok
		return mergeAnimekoV2Pools(aniRes.items, ddRes.items, partial), nil
	}
	if ctx.Err() != nil {
		return CommentsResult{}, ctx.Err()
	}

	return c.fetchV1Comments(ctx, bgmEpID)
}

type animekoPoolFetchResult struct {
	ok      bool
	partial bool
	items   []animekoPoolItem
	err     error
}

func (c *AnimekoPublicClient) fetchV2Pool(ctx context.Context, bgmEpID int64, poolKind string) animekoPoolFetchResult {
	pendingBudget := c.poolPendingTimeout
	if pendingBudget <= 0 {
		pendingBudget = animekoPoolPendingTimeout
	}
	deadline := time.Now().Add(pendingBudget)

	for attempt := 0; attempt <= animekoPoolPendingMaxPolls; attempt++ {
		resp, err := c.fetchV2PoolOnce(ctx, bgmEpID, poolKind)
		if err != nil {
			return animekoPoolFetchResult{err: err}
		}

		status := strings.ToUpper(strings.TrimSpace(resp.Status))
		switch status {
		case "READY":
			return animekoPoolFetchResult{ok: true, items: resp.Items}
		case "UNMATCHED":
			return animekoPoolFetchResult{ok: true}
		case "UNAVAILABLE":
			return animekoPoolFetchResult{ok: true, partial: true}
		case "PENDING":
			if attempt >= animekoPoolPendingMaxPolls {
				return animekoPoolFetchResult{ok: true, partial: true}
			}
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return animekoPoolFetchResult{ok: true, partial: true}
			}
			delayFn := c.pendingRetryDelay
			if delayFn == nil {
				delayFn = defaultAnimekoPendingDelay
			}
			wait := delayFn(resp.RetryAfterSeconds)
			if wait > remaining {
				wait = remaining
			}
			if wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return animekoPoolFetchResult{err: ctx.Err()}
				}
			}
		default:
			if len(resp.Items) > 0 {
				return animekoPoolFetchResult{ok: true, items: resp.Items}
			}
			return animekoPoolFetchResult{err: fmt.Errorf("unexpected animeko %s pool status %q", poolKind, resp.Status)}
		}
	}
	return animekoPoolFetchResult{ok: true, partial: true}
}

func (c *AnimekoPublicClient) fetchV2PoolOnce(ctx context.Context, bgmEpID int64, poolKind string) (animekoPoolResponse, error) {
	var lastErr error
	for _, baseURL := range c.cfg.DanmakuBaseURLs {
		endpoint := fmt.Sprintf("%s/v2/danmaku/episodes/%d/%s", baseURL, bgmEpID, poolKind)
		var resp animekoPoolResponse
		if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return animekoPoolResponse{}, err
			}
			continue
		}
		return resp, nil
	}
	if lastErr != nil {
		return animekoPoolResponse{}, lastErr
	}
	return animekoPoolResponse{}, fmt.Errorf("failed to fetch animeko v2 %s pool for episode %d", poolKind, bgmEpID)
}

func (c *AnimekoPublicClient) fetchV1Comments(ctx context.Context, bgmEpID int64) (CommentsResult, error) {
	var lastErr error
	for _, baseURL := range c.cfg.DanmakuBaseURLs {
		endpoint := fmt.Sprintf("%s/v1/danmaku/%d", baseURL, bgmEpID)
		var resp animekoDanmakuResponse
		if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return CommentsResult{}, err
			}
			continue
		}
		return convertAnimekoDanmaku(resp.DanmakuList), nil
	}
	if lastErr != nil {
		return CommentsResult{}, lastErr
	}
	return CommentsResult{}, fmt.Errorf("failed to fetch animeko danmaku for episode %d", bgmEpID)
}

func (c *AnimekoPublicClient) resolveSubjects(ctx context.Context, refs []animekoSubjectRef) ([]AnimeCandidate, error) {
	resolved := make([]*AnimeCandidate, len(refs))
	errs := make([]error, len(refs))

	sem := make(chan struct{}, animekoFetchWorkers)
	var wg sync.WaitGroup
	for i, ref := range refs {
		wg.Add(1)
		go func(idx int, subject animekoSubjectRef) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errs[idx] = ctx.Err()
				return
			}

			episodes, err := c.fetchSubjectEpisodes(ctx, subject.subjectID)
			if err != nil {
				errs[idx] = err
				return
			}
			if len(episodes) == 0 {
				return
			}
			title := strings.TrimSpace(subject.displayTitle)
			if title == "" && len(subject.aliases) > 0 {
				title = subject.aliases[0]
			}
			resolved[idx] = &AnimeCandidate{
				AnimeID:         encodeAnimekoAnimeID(subject.subjectID),
				AnimeTitle:      title,
				Type:            normalizeBilibiliAnimeType(subject.itemType, ""),
				TypeDescription: "Animeko",
				Episodes:        episodes,
				Aliases:         mergeCandidateAliases(title, subject.aliases),
			}
		}(i, ref)
	}
	wg.Wait()

	var candidates []AnimeCandidate
	seenAnime := make(map[int64]struct{}, len(refs))
	var firstErr error
	for i, cand := range resolved {
		if cand != nil {
			if _, exists := seenAnime[cand.AnimeID]; !exists {
				seenAnime[cand.AnimeID] = struct{}{}
				candidates = append(candidates, *cand)
			}
		} else if errs[i] != nil && firstErr == nil {
			firstErr = errs[i]
		}
	}
	return candidates, firstErr
}

type bgmEpisodeItem struct {
	ID     int64   `json:"id"`
	Type   int     `json:"type"`
	Sort   float64 `json:"sort"`
	Ep     float64 `json:"ep"`
	Name   string  `json:"name"`
	NameCN string  `json:"name_cn"`
}

type flexNumberString string

func (f *flexNumberString) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = flexNumberString(strings.TrimSpace(s))
		return nil
	}
	var num float64
	if err := json.Unmarshal(data, &num); err == nil {
		if !math.IsNaN(num) && !math.IsInf(num, 0) {
			*f = flexNumberString(strconv.FormatFloat(num, 'f', -1, 64))
		}
		return nil
	}
	*f = ""
	return nil
}

type animekoSubjectEpisode struct {
	EpisodeID int64            `json:"episodeId"`
	Sort      flexNumberString `json:"sort"`
	Ep        flexNumberString `json:"ep"`
	Type      string           `json:"type"`
	Name      string           `json:"name"`
	NameCN    string           `json:"nameCn"`
}

func (c *AnimekoPublicClient) fetchSubjectEpisodes(ctx context.Context, subjectID int64) ([]EpisodeCandidate, error) {
	key := strconv.FormatInt(subjectID, 10)
	return c.episodeCache.GetOrLoad(
		ctx,
		key,
		animekoMetaTTL,
		func(eps []EpisodeCandidate) bool { return len(eps) > 0 },
		func(loadCtx context.Context) ([]EpisodeCandidate, error) {
			episodes, animekoErr := c.fetchSubjectEpisodesFromAnimeko(loadCtx, subjectID)
			if animekoErr == nil && len(episodes) > 0 {
				return episodes, nil
			}
			if loadCtx.Err() != nil {
				return nil, loadCtx.Err()
			}
			fallback, bgmErr := c.fetchSubjectEpisodesFromBangumiAPI(loadCtx, subjectID)
			if bgmErr == nil && len(fallback) > 0 {
				return fallback, nil
			}
			if animekoErr != nil {
				return nil, animekoErr
			}
			return fallback, bgmErr
		},
	)
}

func (c *AnimekoPublicClient) fetchSubjectEpisodesFromAnimeko(ctx context.Context, subjectID int64) ([]EpisodeCandidate, error) {
	var lastErr error
	for _, baseURL := range c.cfg.DanmakuBaseURLs {
		endpoint := fmt.Sprintf("%s/v2/subjects/%d", baseURL, subjectID)
		var resp struct {
			Episodes []animekoSubjectEpisode `json:"episodes"`
		}
		if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return nil, err
			}
			continue
		}
		out := make([]EpisodeCandidate, 0, len(resp.Episodes))
		seenEp := make(map[int64]struct{}, len(resp.Episodes))
		for _, ep := range resp.Episodes {
			if ep.EpisodeID <= 0 {
				continue
			}
			epType := strings.ToUpper(strings.TrimSpace(ep.Type))
			isSpecial := false
			switch epType {
			case "MAIN":
				isSpecial = false
			case "SPECIAL", "SP":
				isSpecial = true
			default:
				continue
			}
			if _, dup := seenEp[ep.EpisodeID]; dup {
				continue
			}
			encodedID, ok := encodeAnimekoEpisodeID(ep.EpisodeID)
			if !ok {
				continue
			}
			seenEp[ep.EpisodeID] = struct{}{}
			out = append(out, EpisodeCandidate{
				EpisodeID:    encodedID,
				EpisodeTitle: formatAnimekoSubjectEpisodeTitle(ep, isSpecial),
			})
		}
		if len(out) > 0 {
			return out, nil
		}
		lastErr = fmt.Errorf("animeko subject %d returned no playable episodes", subjectID)
	}
	return nil, lastErr
}

func (c *AnimekoPublicClient) fetchSubjectEpisodesFromBangumiAPI(ctx context.Context, subjectID int64) ([]EpisodeCandidate, error) {
	var out []EpisodeCandidate
	seenEp := make(map[int64]struct{})
	offset := 0
	for page := 0; page < animekoEpisodesMaxPages; page++ {
		endpoint := fmt.Sprintf("%s/v0/episodes?subject_id=%d&limit=%d&offset=%d",
			c.cfg.BangumiAPIBaseURL, subjectID, animekoEpisodesPageLimit, offset)
		var resp struct {
			Data  []bgmEpisodeItem `json:"data"`
			Total int              `json:"total"`
		}
		if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			if len(out) > 0 {
				break
			}
			return nil, err
		}
		for _, ep := range resp.Data {
			if ep.ID <= 0 || (ep.Type != 0 && ep.Type != 1) {
				continue
			}
			if _, dup := seenEp[ep.ID]; dup {
				continue
			}
			encodedID, ok := encodeAnimekoEpisodeID(ep.ID)
			if !ok {
				continue
			}
			seenEp[ep.ID] = struct{}{}
			out = append(out, EpisodeCandidate{
				EpisodeID:    encodedID,
				EpisodeTitle: formatBangumiEpisodeTitle(ep),
			})
		}
		if len(resp.Data) == 0 || offset+len(resp.Data) >= resp.Total || len(resp.Data) < animekoEpisodesPageLimit {
			break
		}
		offset += len(resp.Data)
	}
	return out, nil
}

func (c *AnimekoPublicClient) searchBangumiSubjects(ctx context.Context, query string) ([]animekoSubjectRef, error) {
	endpoint := fmt.Sprintf("%s/v0/search/subjects?limit=%d", c.cfg.BangumiAPIBaseURL, maxAnimekoSubjectMatches)
	payload, err := json.Marshal(map[string]any{
		"keyword": query,
		"filter": map[string]any{
			"type": []int{2},
		},
	})
	if err != nil {
		return nil, err
	}

	var resp struct {
		Data []struct {
			ID       int64  `json:"id"`
			Name     string `json:"name"`
			NameCN   string `json:"name_cn"`
			Platform string `json:"platform"`
		} `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodPost, endpoint, payload, &resp); err != nil {
		return nil, err
	}

	refs := make([]animekoSubjectRef, 0, len(resp.Data))
	seen := make(map[int64]struct{}, len(resp.Data))
	for _, item := range resp.Data {
		if item.ID <= 0 {
			continue
		}
		if _, dup := seen[item.ID]; dup {
			continue
		}
		seen[item.ID] = struct{}{}
		title := strings.TrimSpace(item.NameCN)
		if title == "" {
			title = strings.TrimSpace(item.Name)
		}
		if title == "" {
			continue
		}
		var aliases []string
		if cn := strings.TrimSpace(item.NameCN); cn != "" {
			aliases = append(aliases, cn)
		}
		if orig := strings.TrimSpace(item.Name); orig != "" {
			aliases = append(aliases, orig)
		}
		refs = append(refs, animekoSubjectRef{
			subjectID:    item.ID,
			displayTitle: title,
			itemType:     normalizeBangumiPlatform(item.Platform),
			aliases:      aliases,
		})
	}
	return refs, nil
}

func (c *AnimekoPublicClient) doJSON(ctx context.Context, method, endpoint string, reqBody []byte, out any) error {
	requestCtx, cancel := context.WithTimeout(ctx, defaultTimeout)
	defer cancel()

	var bodyReader io.Reader
	if len(reqBody) > 0 {
		bodyReader = bytes.NewReader(reqBody)
	}
	req, err := http.NewRequestWithContext(requestCtx, method, endpoint, bodyReader)
	if err != nil {
		return err
	}
	opts := browserHeaderOptions{Accept: browserAcceptJSON}
	if len(reqBody) > 0 {
		opts.ContentType = "application/json"
	}
	applyBrowserHeaders(req, opts)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("animeko public request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read animeko public response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("animeko public endpoint returned status %d: %s", resp.StatusCode, responseSnippet(body))
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("animeko public response is too large")
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode animeko public response: %w", err)
	}
	return nil
}

func formatAnimekoSubjectEpisodeTitle(ep animekoSubjectEpisode, isSpecial bool) string {
	epStr := normalizePositiveNumberString(string(ep.Ep))
	sortStr := normalizePositiveNumberString(string(ep.Sort))

	numStr := epStr
	if isSpecial {
		numStr = sortStr
		if numStr == "" {
			numStr = epStr
		}
	} else if numStr == "" {
		numStr = sortStr
	}

	titleText := strings.TrimSpace(ep.NameCN)
	if titleText == "" {
		titleText = strings.TrimSpace(ep.Name)
	}
	return formatBilibiliEpisodeTitle(numStr, titleText, isSpecial)
}

func normalizePositiveNumberString(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return ""
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func formatBangumiEpisodeTitle(ep bgmEpisodeItem) string {
	isSpecial := ep.Type == 1
	var num float64
	if isSpecial {
		num = ep.Sort
		if num <= 0 {
			num = ep.Ep
		}
	} else {
		num = ep.Ep
		if num <= 0 {
			num = ep.Sort
		}
	}
	numStr := ""
	if num > 0 && !math.IsNaN(num) && !math.IsInf(num, 0) {
		numStr = strconv.FormatFloat(num, 'f', -1, 64)
	}
	titleText := strings.TrimSpace(ep.NameCN)
	if titleText == "" {
		titleText = strings.TrimSpace(ep.Name)
	}
	return formatBilibiliEpisodeTitle(numStr, titleText, isSpecial)
}

func normalizeBangumiPlatform(platform string) string {
	lower := strings.ToLower(strings.TrimSpace(platform))
	switch {
	case strings.Contains(lower, "剧场版"), strings.Contains(lower, "劇場版"), strings.Contains(lower, "movie"):
		return "movie"
	case strings.Contains(lower, "ova"), strings.Contains(lower, "oad"):
		return "ova"
	default:
		return "tv"
	}
}

type animekoPoolResponse struct {
	Status              string            `json:"status"`
	RetryAfterSeconds   int               `json:"retryAfterSeconds"`
	DandanplayEpisodeID *int64            `json:"dandanplayEpisodeId"`
	Items               []animekoPoolItem `json:"items"`
}

type animekoPoolItem struct {
	ID       string  `json:"id"`
	PlayTime float64 `json:"playTime"`
	Color    int64   `json:"color"`
	Text     string  `json:"text"`
	Location string  `json:"location"`
	Origin   string  `json:"origin"`
	Quality  int     `json:"quality"`
}

func mergeAnimekoV2Pools(aniItems, dandanItems []animekoPoolItem, partial bool) CommentsResult {
	total := len(aniItems) + len(dandanItems)
	comments := make([]Danmu, 0, total)
	seen := make(map[string]struct{}, total)

	appendPool := func(poolKind string, items []animekoPoolItem) {
		for _, item := range items {
			text := strings.TrimSpace(item.Text)
			if text == "" {
				continue
			}
			playTimeMs := item.PlayTime
			if math.IsNaN(playTimeMs) || math.IsInf(playTimeMs, 0) || playTimeMs < 0 {
				continue
			}
			seconds := playTimeMs / 1000.0
			mode := animekoLocationMode(item.Location)

			var key string
			if id := strings.TrimSpace(item.ID); id != "" {
				origin := strings.ToUpper(strings.TrimSpace(item.Origin))
				key = poolKind + ":" + origin + ":" + id
			} else {
				key = fmt.Sprintf("%s:%.3f|%d|%s", poolKind, seconds, mode, text)
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}

			comments = append(comments, Danmu{
				Text:  text,
				Mode:  mode,
				Color: formatAnimekoColor(item.Color),
				Time:  seconds,
			})
		}
	}

	appendPool("ani", aniItems)
	appendPool("dandanplay", dandanItems)

	sort.SliceStable(comments, func(i, j int) bool {
		return comments[i].Time < comments[j].Time
	})

	return CommentsResult{
		Comments: comments,
		Count:    len(comments),
		Partial:  partial,
	}
}

type animekoDanmakuResponse struct {
	DanmakuList []animekoDanmakuItem `json:"danmakuList"`
}

type animekoDanmakuItem struct {
	ID          string `json:"id"`
	DanmakuInfo struct {
		PlayTime float64 `json:"playTime"`
		Color    int64   `json:"color"`
		Text     string  `json:"text"`
		Location string  `json:"location"`
	} `json:"danmakuInfo"`
}

func convertAnimekoDanmaku(items []animekoDanmakuItem) CommentsResult {
	comments := make([]Danmu, 0, len(items))
	seen := make(map[string]struct{}, len(items))

	for _, item := range items {
		text := strings.TrimSpace(item.DanmakuInfo.Text)
		if text == "" {
			continue
		}
		playTimeMs := item.DanmakuInfo.PlayTime
		if math.IsNaN(playTimeMs) || math.IsInf(playTimeMs, 0) || playTimeMs < 0 {
			continue
		}
		seconds := playTimeMs / 1000.0
		mode := animekoLocationMode(item.DanmakuInfo.Location)

		key := ""
		if id := strings.TrimSpace(item.ID); id != "" {
			key = "id:" + id
		} else {
			key = fmt.Sprintf("%.3f|%d|%s", seconds, mode, text)
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		comments = append(comments, Danmu{
			Text:  text,
			Mode:  mode,
			Color: formatAnimekoColor(item.DanmakuInfo.Color),
			Time:  seconds,
		})
	}

	sort.SliceStable(comments, func(i, j int) bool {
		return comments[i].Time < comments[j].Time
	})

	return CommentsResult{
		Comments: comments,
		Count:    len(comments),
		Partial:  false,
	}
}

func animekoLocationMode(location string) int {
	switch strings.ToUpper(strings.TrimSpace(location)) {
	case "TOP":
		return 1
	case "BOTTOM":
		return 2
	default:
		return 0
	}
}

func formatAnimekoColor(raw int64) string {
	if raw == 0 {
		return "#ffffff"
	}
	rgb := uint32(raw) & 0x00ffffff
	return fmt.Sprintf("#%06x", rgb)
}
