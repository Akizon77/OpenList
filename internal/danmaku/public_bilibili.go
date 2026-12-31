package danmaku

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// bilibiliEpisodeIDBase namespaces Bilibili cid values above normal Dandanplay episode IDs
	// while remaining well within JavaScript's Number.MAX_SAFE_INTEGER (9_007_199_254_740_991).
	bilibiliEpisodeIDBase int64 = 10_000_000_000_000
	bilibiliAnimeIDBase   int64 = 10_000_000_000_000

	defaultBilibiliAPIBaseURL     = "https://api.bilibili.com"
	defaultBilibiliCommentBaseURL = "https://comment.bilibili.com"

	bangumiIndexTTL         = 12 * time.Hour
	bilibiliMetaTTL         = 6 * time.Hour
	bilibiliBuvidTTL        = 12 * time.Hour
	maxBilibiliMediaMatches = 6
	bilibiliFetchWorkers    = 4
)

var (
	defaultBangumiDataURLs = []string{
		"https://cdn.jsdelivr.net/npm/bangumi-data@0.3/dist/data.json",
		"https://unpkg.com/bangumi-data@0.3/dist/data.json",
	}
	htmlTagPattern         = regexp.MustCompile(`<[^>]+>`)
	biliRegionSuffixRegexp = regexp.MustCompile(`\s*[\(（]\s*(?:僅限港澳台地區|仅限港澳台地区|僅限台灣地區|仅限台湾地区|港澳台|中配|粤语|粵語)\s*[\)）]\s*$`)
	pureDigitsPattern      = regexp.MustCompile(`^\d+(?:\.\d+)?$`)
)

// BangumiDataStore downloads, parses, and caches the public bangumi-data JSON index
// so multiple providers (Bilibili and Animeko) share a single in-memory index.
type BangumiDataStore struct {
	urls       []string
	httpClient *http.Client
	indexCache *ttlCache[*bangumiIndex]
}

// NewBangumiDataStore constructs a shared bangumi-data index store.
func NewBangumiDataStore(urls []string, httpClient *http.Client) *BangumiDataStore {
	return &BangumiDataStore{
		urls:       normalizeURLList(urls, defaultBangumiDataURLs, false),
		httpClient: cloneHTTPClient(httpClient),
		indexCache: newTTLCache[*bangumiIndex](4),
	}
}

func normalizeURLList(urls, defaults []string, trimTrailingSlash bool) []string {
	source := urls
	if len(source) == 0 {
		source = defaults
	}
	out := make([]string, 0, len(source))
	seen := make(map[string]struct{}, len(source))
	for _, raw := range source {
		u := strings.TrimSpace(raw)
		if trimTrailingSlash {
			u = strings.TrimRight(u, "/")
		}
		if u == "" {
			continue
		}
		if _, exists := seen[u]; exists {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	if len(out) == 0 {
		return append([]string(nil), defaults...)
	}
	return out
}

// Load returns the cached bangumi-data index, downloading it from CDN on cache miss.
func (s *BangumiDataStore) Load(ctx context.Context) (*bangumiIndex, error) {
	return s.indexCache.GetOrLoad(
		ctx,
		"bangumi-data",
		bangumiIndexTTL,
		func(idx *bangumiIndex) bool { return idx != nil && len(idx.entries) > 0 },
		func(loadCtx context.Context) (*bangumiIndex, error) {
			var lastErr error
			for _, dataURL := range s.urls {
				body, err := s.fetchBytes(loadCtx, dataURL)
				if err != nil {
					lastErr = err
					if loadCtx.Err() != nil {
						return nil, err
					}
					continue
				}
				var doc bangumiDataDocument
				if err := json.Unmarshal(body, &doc); err != nil {
					lastErr = fmt.Errorf("decode bangumi-data: %w", err)
					continue
				}
				idx := buildBangumiIndex(doc.Items)
				if len(idx.entries) == 0 {
					lastErr = fmt.Errorf("bangumi-data contained no usable entries")
					continue
				}
				return idx, nil
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("bangumi-data unavailable")
		},
	)
}

func (s *BangumiDataStore) fetchBytes(ctx context.Context, endpoint string) ([]byte, error) {
	requestCtx, cancel := context.WithTimeout(ctx, defaultTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	applyBrowserHeaders(req, browserHeaderOptions{Accept: browserAcceptJSON})

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("bangumi-data request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read bangumi-data response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("bangumi-data endpoint returned status %d: %s", resp.StatusCode, responseSnippet(body))
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("bangumi-data response is too large")
	}
	return body, nil
}

// BilibiliPublicConfig configures the public Bilibili + bangumi-data danmaku provider.
type BilibiliPublicConfig struct {
	BangumiData      *BangumiDataStore
	BangumiDataURLs  []string
	APIBaseURL       string
	CommentBaseURL   string
	DisablePGCSearch bool
}

// BilibiliPublicClient fetches episode metadata and danmaku from public bangumi-data CDN
// and official public Bilibili endpoints without requiring login or Dandanplay proxies.
type BilibiliPublicClient struct {
	cfg         BilibiliPublicConfig
	httpClient  *http.Client
	bangumiData *BangumiDataStore
	mediaCache  *ttlCache[biliMediaInfo]
	seasonCache *ttlCache[[]EpisodeCandidate]
	buvidCache  *ttlCache[string]
}

// NewBilibiliPublicClient constructs a BilibiliPublicClient with sensible defaults.
func NewBilibiliPublicClient(cfg BilibiliPublicConfig, httpClient *http.Client) *BilibiliPublicClient {
	client := cloneHTTPClient(httpClient)
	store := cfg.BangumiData
	if store == nil {
		store = NewBangumiDataStore(cfg.BangumiDataURLs, client)
	}
	cfg.APIBaseURL = strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if cfg.APIBaseURL == "" {
		cfg.APIBaseURL = defaultBilibiliAPIBaseURL
	}
	cfg.CommentBaseURL = strings.TrimRight(strings.TrimSpace(cfg.CommentBaseURL), "/")
	if cfg.CommentBaseURL == "" {
		cfg.CommentBaseURL = defaultBilibiliCommentBaseURL
	}
	return &BilibiliPublicClient{
		cfg:         cfg,
		httpClient:  client,
		bangumiData: store,
		mediaCache:  newTTLCache[biliMediaInfo](512),
		seasonCache: newTTLCache[[]EpisodeCandidate](512),
		buvidCache:  newTTLCache[string](4),
	}
}

// IsBilibiliEpisodeID reports whether episodeID belongs to the Bilibili public provider namespace.
func IsBilibiliEpisodeID(episodeID int64) bool {
	return episodeID > bilibiliEpisodeIDBase && episodeID < animekoEpisodeIDBase
}

func encodeBilibiliEpisodeID(cid int64) (int64, bool) {
	if cid <= 0 || cid >= bilibiliEpisodeIDBase {
		return 0, false
	}
	return bilibiliEpisodeIDBase + cid, true
}

func decodeBilibiliEpisodeID(episodeID int64) (int64, bool) {
	if !IsBilibiliEpisodeID(episodeID) {
		return 0, false
	}
	return episodeID - bilibiliEpisodeIDBase, true
}

func encodeBilibiliAnimeID(seasonID int64) int64 {
	if seasonID <= 0 {
		return 0
	}
	return bilibiliAnimeIDBase + seasonID
}

type bangumiDataDocument struct {
	Items []bangumiDataItem `json:"items"`
}

type bangumiDataItem struct {
	Title          string              `json:"title"`
	TitleTranslate map[string][]string `json:"titleTranslate"`
	Type           string              `json:"type"`
	Sites          []bangumiDataSite   `json:"sites"`
}

type bangumiDataSite struct {
	Site string `json:"site"`
	ID   string `json:"id"`
}

type bangumiEntry struct {
	mediaID       int64
	bangumiID     int64
	isMainland    bool
	displayTitle  string
	itemType      string
	aliases       []string
	compactTitles []string
}

type bangumiIndex struct {
	entries  []bangumiEntry
	exactMap map[string][]int
}

type biliMediaInfo struct {
	SeasonID int64
	Title    string
	TypeName string
}

// SearchEpisodes searches bangumi-data and (if needed) Bilibili's public PGC search API,
// returning AnimeCandidates whose episodes carry namespaced Bilibili CIDs.
func (c *BilibiliPublicClient) SearchEpisodes(ctx context.Context, query string) ([]AnimeCandidate, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}

	var firstErr error
	index, err := c.bangumiData.Load(ctx)
	if err != nil {
		firstErr = err
	} else if index != nil {
		matched := index.searchBilibili(query, maxBilibiliMediaMatches)
		if len(matched) > 0 {
			candidates, resolveErr := c.resolveBangumiEntries(ctx, matched)
			if len(candidates) > 0 {
				return candidates, nil
			}
			if resolveErr != nil && firstErr == nil {
				firstErr = resolveErr
			}
		}
	}

	if !c.cfg.DisablePGCSearch {
		candidates, searchErr := c.searchPGC(ctx, query)
		if len(candidates) > 0 {
			return candidates, nil
		}
		if searchErr != nil && firstErr == nil {
			firstErr = searchErr
		}
	}

	return nil, firstErr
}

// Comments fetches and parses public Bilibili XML danmaku for a namespaced Bilibili episode ID.
func (c *BilibiliPublicClient) Comments(ctx context.Context, episodeID int64) (CommentsResult, error) {
	cid, ok := decodeBilibiliEpisodeID(episodeID)
	if !ok {
		return CommentsResult{}, fmt.Errorf("invalid bilibili episode id")
	}

	urls := []string{
		fmt.Sprintf("%s/%d.xml", c.cfg.CommentBaseURL, cid),
		fmt.Sprintf("%s/x/v1/dm/list.so?oid=%d", c.cfg.APIBaseURL, cid),
	}

	var lastErr error
	for _, endpoint := range urls {
		raw, contentEncoding, err := c.doGetBytes(ctx, endpoint, browserAcceptXML, "")
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return CommentsResult{}, err
			}
			continue
		}
		xmlBytes, err := decodeBilibiliXMLBody(raw, contentEncoding)
		if err != nil {
			lastErr = err
			continue
		}
		result, err := parseBilibiliDanmakuXML(xmlBytes)
		if err != nil {
			lastErr = err
			continue
		}
		return result, nil
	}
	if lastErr != nil {
		return CommentsResult{}, lastErr
	}
	return CommentsResult{}, fmt.Errorf("failed to fetch bilibili danmaku for cid %d", cid)
}

func buildBangumiIndex(items []bangumiDataItem) *bangumiIndex {
	idx := &bangumiIndex{
		entries:  make([]bangumiEntry, 0, len(items)),
		exactMap: make(map[string][]int, len(items)),
	}

	for _, item := range items {
		mediaID, isMainland := extractBilibiliSiteID(item.Sites)
		bangumiID := extractBangumiSiteID(item.Sites)
		if mediaID <= 0 && bangumiID <= 0 {
			continue
		}
		aliases := collectBangumiTitles(item)
		if len(aliases) == 0 {
			continue
		}
		compactSet := make(map[string]struct{}, len(aliases))
		compactList := make([]string, 0, len(aliases))
		entryIdx := len(idx.entries)
		for _, alias := range aliases {
			norm := normalizeMatchTitle(alias)
			if norm != "" {
				idx.addExact(norm, entryIdx)
			}
			stripped := normalizeMatchTitle(stripSeasonSuffix(alias))
			if stripped != "" && stripped != norm {
				idx.addExact(stripped, entryIdx)
			}
			compact := strings.ReplaceAll(stripped, " ", "")
			if compact != "" {
				if _, seen := compactSet[compact]; !seen {
					compactSet[compact] = struct{}{}
					compactList = append(compactList, compact)
				}
				idx.addExact(compact, entryIdx)
			}
		}

		idx.entries = append(idx.entries, bangumiEntry{
			mediaID:       mediaID,
			bangumiID:     bangumiID,
			isMainland:    isMainland,
			displayTitle:  aliases[0],
			itemType:      item.Type,
			aliases:       aliases,
			compactTitles: compactList,
		})
	}
	return idx
}

func (idx *bangumiIndex) addExact(key string, entryIdx int) {
	list := idx.exactMap[key]
	if len(list) > 0 && list[len(list)-1] == entryIdx {
		return
	}
	idx.exactMap[key] = append(list, entryIdx)
}

func extractBilibiliSiteID(sites []bangumiDataSite) (int64, bool) {
	var hkID int64
	for _, s := range sites {
		switch s.Site {
		case "bilibili":
			if id, err := strconv.ParseInt(strings.TrimSpace(s.ID), 10, 64); err == nil && id > 0 {
				return id, true
			}
		case "bilibili_hk_mo_tw":
			if hkID == 0 {
				if id, err := strconv.ParseInt(strings.TrimSpace(s.ID), 10, 64); err == nil && id > 0 {
					hkID = id
				}
			}
		}
	}
	if hkID > 0 {
		return hkID, false
	}
	return 0, false
}

func extractBangumiSiteID(sites []bangumiDataSite) int64 {
	for _, s := range sites {
		if s.Site == "bangumi" {
			if id, err := strconv.ParseInt(strings.TrimSpace(s.ID), 10, 64); err == nil && id > 0 {
				return id
			}
		}
	}
	return 0
}

func collectBangumiTitles(item bangumiDataItem) []string {
	var raw []string
	raw = append(raw, item.TitleTranslate["zh-Hans"]...)
	raw = append(raw, item.TitleTranslate["zh-Hant"]...)
	if strings.TrimSpace(item.Title) != "" {
		raw = append(raw, item.Title)
	}
	raw = append(raw, item.TitleTranslate["en"]...)

	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func (idx *bangumiIndex) search(query string, limit int) []bangumiEntry {
	return idx.searchBilibili(query, limit)
}

func (idx *bangumiIndex) searchBilibili(query string, limit int) []bangumiEntry {
	return idx.searchFiltered(query, limit, true, func(e bangumiEntry) int64 { return e.mediaID })
}

func (idx *bangumiIndex) searchBangumi(query string, limit int) []bangumiEntry {
	return idx.searchFiltered(query, limit, false, func(e bangumiEntry) int64 { return e.bangumiID })
}

func (idx *bangumiIndex) searchFiltered(query string, limit int, preferMainland bool, keyFn func(bangumiEntry) int64) []bangumiEntry {
	qNorm := normalizeMatchTitle(query)
	qStripped := normalizeMatchTitle(stripSeasonSuffix(query))
	qCompact := strings.ReplaceAll(qStripped, " ", "")
	if qCompact == "" {
		return nil
	}

	type scoredEntry struct {
		entryIdx int
		score    int
	}
	scores := make(map[int]int)
	setMax := func(entryIdx, score int) {
		if keyFn(idx.entries[entryIdx]) <= 0 {
			return
		}
		if score > scores[entryIdx] {
			scores[entryIdx] = score
		}
	}

	for _, key := range []string{qNorm, qStripped, qCompact} {
		if key == "" {
			continue
		}
		for _, entryIdx := range idx.exactMap[key] {
			setMax(entryIdx, 100)
		}
	}

	qRunes := utf8.RuneCountInString(qCompact)
	if qRunes >= 2 {
		for entryIdx, entry := range idx.entries {
			if keyFn(entry) <= 0 || scores[entryIdx] >= 100 {
				continue
			}
			for _, alias := range entry.aliases {
				if s := titleScore(query, alias); s > 0 {
					setMax(entryIdx, s)
				}
			}
			if scores[entryIdx] == 0 && qRunes >= 3 {
				for _, compact := range entry.compactTitles {
					if strings.Contains(compact, qCompact) {
						setMax(entryIdx, 60)
						break
					}
				}
			}
		}
	}

	if len(scores) == 0 {
		return nil
	}

	ranked := make([]scoredEntry, 0, len(scores))
	for entryIdx, score := range scores {
		ranked = append(ranked, scoredEntry{entryIdx: entryIdx, score: score})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		ei := idx.entries[ranked[i].entryIdx]
		ej := idx.entries[ranked[j].entryIdx]
		if preferMainland && ei.isMainland != ej.isMainland {
			return ei.isMainland
		}
		li := utf8.RuneCountInString(ei.displayTitle)
		lj := utf8.RuneCountInString(ej.displayTitle)
		if li != lj {
			return li < lj
		}
		return ranked[i].entryIdx < ranked[j].entryIdx
	})

	result := make([]bangumiEntry, 0, limit)
	seenKeys := make(map[int64]struct{}, limit)
	for _, item := range ranked {
		entry := idx.entries[item.entryIdx]
		k := keyFn(entry)
		if k <= 0 {
			continue
		}
		if _, exists := seenKeys[k]; exists {
			continue
		}
		seenKeys[k] = struct{}{}
		result = append(result, entry)
		if len(result) >= limit {
			break
		}
	}
	return result
}

func (c *BilibiliPublicClient) resolveBangumiEntries(ctx context.Context, entries []bangumiEntry) ([]AnimeCandidate, error) {
	resolved := make([]*AnimeCandidate, len(entries))
	errs := make([]error, len(entries))

	sem := make(chan struct{}, bilibiliFetchWorkers)
	var wg sync.WaitGroup
	for i, entry := range entries {
		wg.Add(1)
		go func(idx int, ent bangumiEntry) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errs[idx] = ctx.Err()
				return
			}

			media, err := c.fetchMediaInfo(ctx, ent.mediaID)
			if err != nil {
				errs[idx] = err
				return
			}
			if media.SeasonID <= 0 {
				return
			}
			episodes, err := c.fetchSeasonEpisodes(ctx, media.SeasonID)
			if err != nil {
				errs[idx] = err
				return
			}
			if len(episodes) == 0 {
				return
			}

			title := strings.TrimSpace(media.Title)
			if title == "" {
				title = ent.displayTitle
			}
			aliases := mergeCandidateAliases(title, ent.aliases)
			resolved[idx] = &AnimeCandidate{
				AnimeID:         encodeBilibiliAnimeID(media.SeasonID),
				AnimeTitle:      title,
				Type:            normalizeBilibiliAnimeType(ent.itemType, media.TypeName),
				TypeDescription: fallbackString(media.TypeName, "Bilibili"),
				Episodes:        episodes,
				Aliases:         aliases,
			}
		}(i, entry)
	}
	wg.Wait()

	var candidates []AnimeCandidate
	seenSeasons := make(map[int64]struct{}, len(entries))
	var firstErr error
	for i, cand := range resolved {
		if cand != nil {
			if _, exists := seenSeasons[cand.AnimeID]; !exists {
				seenSeasons[cand.AnimeID] = struct{}{}
				candidates = append(candidates, *cand)
			}
		} else if errs[i] != nil && firstErr == nil {
			firstErr = errs[i]
		}
	}
	return candidates, firstErr
}

func (c *BilibiliPublicClient) fetchMediaInfo(ctx context.Context, mediaID int64) (biliMediaInfo, error) {
	key := strconv.FormatInt(mediaID, 10)
	return c.mediaCache.GetOrLoad(
		ctx,
		key,
		bilibiliMetaTTL,
		func(info biliMediaInfo) bool { return info.SeasonID > 0 },
		func(loadCtx context.Context) (biliMediaInfo, error) {
			endpoint := fmt.Sprintf("%s/pgc/review/user?media_id=%d", c.cfg.APIBaseURL, mediaID)
			var resp struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
				Result  struct {
					Media struct {
						SeasonID int64  `json:"season_id"`
						Title    string `json:"title"`
						TypeName string `json:"type_name"`
					} `json:"media"`
				} `json:"result"`
			}
			if err := c.doGetJSON(loadCtx, endpoint, "", &resp); err != nil {
				return biliMediaInfo{}, err
			}
			if resp.Code != 0 {
				return biliMediaInfo{}, fmt.Errorf("bilibili review api error %d: %s", resp.Code, resp.Message)
			}
			return biliMediaInfo{
				SeasonID: resp.Result.Media.SeasonID,
				Title:    strings.TrimSpace(resp.Result.Media.Title),
				TypeName: strings.TrimSpace(resp.Result.Media.TypeName),
			}, nil
		},
	)
}

type biliSectionEpisode struct {
	CID       int64  `json:"cid"`
	Title     string `json:"title"`
	LongTitle string `json:"long_title"`
	Badge     string `json:"badge"`
}

func (c *BilibiliPublicClient) fetchSeasonEpisodes(ctx context.Context, seasonID int64) ([]EpisodeCandidate, error) {
	key := strconv.FormatInt(seasonID, 10)
	return c.seasonCache.GetOrLoad(
		ctx,
		key,
		bilibiliMetaTTL,
		func(eps []EpisodeCandidate) bool { return len(eps) > 0 },
		func(loadCtx context.Context) ([]EpisodeCandidate, error) {
			episodes, err := c.fetchSeasonEpisodesFromSection(loadCtx, seasonID)
			if err == nil && len(episodes) > 0 {
				return episodes, nil
			}
			fallback, fbErr := c.fetchSeasonEpisodesFromView(loadCtx, seasonID)
			if fbErr == nil && len(fallback) > 0 {
				return fallback, nil
			}
			if err != nil {
				return nil, err
			}
			return nil, fbErr
		},
	)
}

func (c *BilibiliPublicClient) fetchSeasonEpisodesFromSection(ctx context.Context, seasonID int64) ([]EpisodeCandidate, error) {
	endpoint := fmt.Sprintf("%s/pgc/web/season/section?season_id=%d", c.cfg.APIBaseURL, seasonID)
	var resp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Result  struct {
			MainSection struct {
				Title    string               `json:"title"`
				Episodes []biliSectionEpisode `json:"episodes"`
			} `json:"main_section"`
			Section []struct {
				Title    string               `json:"title"`
				Episodes []biliSectionEpisode `json:"episodes"`
			} `json:"section"`
		} `json:"result"`
	}
	if err := c.doGetJSON(ctx, endpoint, "", &resp); err != nil {
		return nil, err
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("bilibili section api error %d: %s", resp.Code, resp.Message)
	}

	var out []EpisodeCandidate
	seenCID := make(map[int64]struct{})
	appendEpisodes := func(items []biliSectionEpisode, isSpecial bool) {
		for _, ep := range items {
			if ep.CID <= 0 {
				continue
			}
			if isPromoEpisode(ep) {
				continue
			}
			if _, dup := seenCID[ep.CID]; dup {
				continue
			}
			encodedID, ok := encodeBilibiliEpisodeID(ep.CID)
			if !ok {
				continue
			}
			seenCID[ep.CID] = struct{}{}
			out = append(out, EpisodeCandidate{
				EpisodeID:    encodedID,
				EpisodeTitle: formatBilibiliEpisodeTitle(ep.Title, ep.LongTitle, isSpecial),
			})
		}
	}

	appendEpisodes(resp.Result.MainSection.Episodes, false)
	for _, sec := range resp.Result.Section {
		include, isSpecial := shouldIncludeBilibiliSection(sec.Title)
		if !include {
			continue
		}
		appendEpisodes(sec.Episodes, isSpecial)
	}
	return out, nil
}

func (c *BilibiliPublicClient) fetchSeasonEpisodesFromView(ctx context.Context, seasonID int64) ([]EpisodeCandidate, error) {
	endpoint := fmt.Sprintf("%s/pgc/view/web/season?season_id=%d", c.cfg.APIBaseURL, seasonID)
	var resp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Result  struct {
			Episodes []biliSectionEpisode `json:"episodes"`
		} `json:"result"`
	}
	if err := c.doGetJSON(ctx, endpoint, "", &resp); err != nil {
		return nil, err
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("bilibili view season api error %d: %s", resp.Code, resp.Message)
	}

	out := make([]EpisodeCandidate, 0, len(resp.Result.Episodes))
	seenCID := make(map[int64]struct{}, len(resp.Result.Episodes))
	for _, ep := range resp.Result.Episodes {
		if ep.CID <= 0 || isPromoEpisode(ep) {
			continue
		}
		if _, dup := seenCID[ep.CID]; dup {
			continue
		}
		encodedID, ok := encodeBilibiliEpisodeID(ep.CID)
		if !ok {
			continue
		}
		seenCID[ep.CID] = struct{}{}
		out = append(out, EpisodeCandidate{
			EpisodeID:    encodedID,
			EpisodeTitle: formatBilibiliEpisodeTitle(ep.Title, ep.LongTitle, false),
		})
	}
	return out, nil
}

func (c *BilibiliPublicClient) searchPGC(ctx context.Context, query string) ([]AnimeCandidate, error) {
	buvid, err := c.fetchGuestBuvid(ctx)
	if err != nil {
		return nil, err
	}
	cookie := ""
	if buvid != "" {
		cookie = "buvid3=" + buvid
	}

	type pgcHit struct {
		seasonID int64
		title    string
		typeName string
		itemType string
	}

	searchTypes := []string{"media_bangumi", "media_ft"}
	typeHits := make([][]pgcHit, len(searchTypes))
	typeErrs := make([]error, len(searchTypes))

	var searchWG sync.WaitGroup
	for i, searchType := range searchTypes {
		searchWG.Add(1)
		go func(idx int, st string) {
			defer searchWG.Done()
			params := url.Values{}
			params.Set("search_type", st)
			params.Set("keyword", query)
			endpoint := c.cfg.APIBaseURL + "/x/web-interface/search/type?" + params.Encode()

			var resp struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
				Data    struct {
					Result []struct {
						SeasonID       int64  `json:"season_id"`
						Title          string `json:"title"`
						SeasonTypeName string `json:"season_type_name"`
					} `json:"result"`
				} `json:"data"`
			}
			if err := c.doGetJSON(ctx, endpoint, cookie, &resp); err != nil {
				typeErrs[idx] = err
				return
			}
			if resp.Code != 0 {
				typeErrs[idx] = fmt.Errorf("bilibili search api error %d: %s", resp.Code, resp.Message)
				return
			}
			seenLocal := make(map[int64]struct{}, len(resp.Data.Result))
			list := make([]pgcHit, 0, len(resp.Data.Result))
			for _, item := range resp.Data.Result {
				if item.SeasonID <= 0 {
					continue
				}
				if _, exists := seenLocal[item.SeasonID]; exists {
					continue
				}
				seenLocal[item.SeasonID] = struct{}{}
				cleanTitle := strings.TrimSpace(htmlTagPattern.ReplaceAllString(item.Title, ""))
				itemType := "tv"
				if st == "media_ft" {
					itemType = "movie"
				}
				list = append(list, pgcHit{
					seasonID: item.SeasonID,
					title:    cleanTitle,
					typeName: strings.TrimSpace(item.SeasonTypeName),
					itemType: itemType,
				})
				if len(list) >= maxBilibiliMediaMatches {
					break
				}
			}
			typeHits[idx] = list
		}(i, searchType)
	}
	searchWG.Wait()

	var hits []pgcHit
	var lastErr error
	for i := range searchTypes {
		if len(typeHits[i]) > 0 {
			hits = typeHits[i]
			break
		}
		if typeErrs[i] != nil && lastErr == nil {
			lastErr = typeErrs[i]
		}
	}
	if len(hits) == 0 {
		return nil, lastErr
	}

	resolved := make([]*AnimeCandidate, len(hits))
	epErrs := make([]error, len(hits))
	sem := make(chan struct{}, bilibiliFetchWorkers)
	var epWG sync.WaitGroup
	for i, hit := range hits {
		epWG.Add(1)
		go func(idx int, h pgcHit) {
			defer epWG.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				epErrs[idx] = ctx.Err()
				return
			}
			episodes, err := c.fetchSeasonEpisodes(ctx, h.seasonID)
			if err != nil {
				epErrs[idx] = err
				return
			}
			if len(episodes) == 0 {
				return
			}
			resolved[idx] = &AnimeCandidate{
				AnimeID:         encodeBilibiliAnimeID(h.seasonID),
				AnimeTitle:      h.title,
				Type:            normalizeBilibiliAnimeType(h.itemType, h.typeName),
				TypeDescription: fallbackString(h.typeName, "Bilibili"),
				Episodes:        episodes,
				Aliases:         mergeCandidateAliases(h.title, nil),
			}
		}(i, hit)
	}
	epWG.Wait()

	candidates := make([]AnimeCandidate, 0, len(hits))
	for i, cand := range resolved {
		if cand != nil {
			candidates = append(candidates, *cand)
		} else if epErrs[i] != nil && lastErr == nil {
			lastErr = epErrs[i]
		}
	}
	if len(candidates) == 0 {
		return nil, lastErr
	}
	return candidates, nil
}

func (c *BilibiliPublicClient) fetchGuestBuvid(ctx context.Context) (string, error) {
	return c.buvidCache.GetOrLoad(
		ctx,
		"buvid3",
		bilibiliBuvidTTL,
		func(v string) bool { return v != "" },
		func(loadCtx context.Context) (string, error) {
			endpoint := c.cfg.APIBaseURL + "/x/frontend/finger/spi"
			var resp struct {
				Code int `json:"code"`
				Data struct {
					B3 string `json:"b_3"`
				} `json:"data"`
			}
			if err := c.doGetJSON(loadCtx, endpoint, "", &resp); err != nil {
				return "", err
			}
			if resp.Code != 0 {
				return "", fmt.Errorf("bilibili spi error %d", resp.Code)
			}
			return strings.TrimSpace(resp.Data.B3), nil
		},
	)
}

func (c *BilibiliPublicClient) doGetJSON(ctx context.Context, endpoint, cookie string, out any) error {
	body, _, err := c.doGetBytes(ctx, endpoint, browserAcceptJSON, cookie)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode bilibili response: %w", err)
	}
	return nil
}

func (c *BilibiliPublicClient) doGetBytes(ctx context.Context, endpoint, accept, cookie string) ([]byte, string, error) {
	requestCtx, cancel := context.WithTimeout(ctx, defaultTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "", err
	}
	applyBrowserHeaders(req, browserHeaderOptions{
		Accept:    accept,
		Referer:   "https://www.bilibili.com/",
		Origin:    "https://www.bilibili.com",
		FetchSite: "same-site",
		Cookie:    cookie,
	})

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("bilibili public request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("read bilibili public response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("bilibili public endpoint returned status %d: %s", resp.StatusCode, responseSnippet(body))
	}
	if len(body) > maxResponseBytes {
		return nil, "", fmt.Errorf("bilibili public response is too large")
	}
	return body, resp.Header.Get("Content-Encoding"), nil
}

func shouldIncludeBilibiliSection(title string) (include bool, isSpecial bool) {
	lower := strings.ToLower(strings.TrimSpace(title))
	if lower == "" {
		return false, false
	}
	for _, skip := range []string{"预告", "預告", "pv", "cm", "花絮", "访谈", "訪談", "音乐", "音樂", "宣传", "宣傳", "彩蛋", "直播", "活动", "活動"} {
		if strings.Contains(lower, skip) {
			return false, false
		}
	}
	for _, sp := range []string{"sp", "ova", "oad", "番外", "特别", "特別", "特典", "小剧场", "小劇場"} {
		if strings.Contains(lower, sp) {
			return true, true
		}
	}
	for _, main := range []string{"正片", "剧场版", "劇場版", "总集篇", "總集篇"} {
		if strings.Contains(lower, main) {
			return true, false
		}
	}
	return false, false
}

func isPromoEpisode(ep biliSectionEpisode) bool {
	titleUpper := strings.ToUpper(strings.TrimSpace(ep.Title))
	if strings.Contains(ep.Title, "预告") || strings.Contains(ep.Title, "預告") || strings.HasPrefix(titleUpper, "PV") {
		return true
	}
	if strings.TrimSpace(ep.Badge) == "预告" && !pureDigitsPattern.MatchString(strings.TrimSpace(ep.Title)) {
		return true
	}
	return false
}

func formatBilibiliEpisodeTitle(epTitle, longTitle string, isSpecial bool) string {
	epTitle = strings.TrimSpace(epTitle)
	longTitle = strings.TrimSpace(longTitle)

	var prefix string
	switch {
	case epTitle == "":
		prefix = longTitle
		longTitle = ""
	case pureDigitsPattern.MatchString(epTitle):
		if isSpecial {
			prefix = "SP" + epTitle
		} else {
			prefix = "第" + epTitle + "话"
		}
	default:
		prefix = epTitle
	}

	if longTitle == "" || strings.EqualFold(longTitle, epTitle) || strings.EqualFold(longTitle, prefix) {
		return prefix
	}
	return prefix + " " + longTitle
}

func mergeCandidateAliases(primary string, extra []string) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		key := strings.ToLower(v)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, v)
		stripped := strings.TrimSpace(biliRegionSuffixRegexp.ReplaceAllString(v, ""))
		if stripped != "" && strings.ToLower(stripped) != key {
			if _, ok := seen[strings.ToLower(stripped)]; !ok {
				seen[strings.ToLower(stripped)] = struct{}{}
				out = append(out, stripped)
			}
		}
	}
	add(primary)
	for _, item := range extra {
		add(item)
	}
	return out
}

func normalizeBilibiliAnimeType(itemType, typeName string) string {
	lowerType := strings.ToLower(strings.TrimSpace(itemType))
	if lowerType == "movie" || strings.Contains(typeName, "电影") || strings.Contains(typeName, "剧场版") {
		return "movie"
	}
	if lowerType == "ova" {
		return "ova"
	}
	return "tvseries"
}

func fallbackString(primary, fallback string) string {
	if strings.TrimSpace(primary) != "" {
		return strings.TrimSpace(primary)
	}
	return fallback
}

func decodeBilibiliXMLBody(raw []byte, contentEncoding string) ([]byte, error) {
	trimmed := bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty bilibili danmaku response")
	}
	if bytes.HasPrefix(trimmed, []byte("<")) {
		return trimmed, nil
	}

	// Gzip magic bytes
	if len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		gz, err := gzip.NewReader(bytes.NewReader(raw))
		if err == nil {
			defer gz.Close()
			if out, err := io.ReadAll(io.LimitReader(gz, maxResponseBytes)); err == nil && len(bytes.TrimSpace(out)) > 0 {
				return out, nil
			}
		}
	}

	// Raw deflate (used by comment.bilibili.com/{cid}.xml and x/v1/dm/list.so)
	flateReader := flate.NewReader(bytes.NewReader(raw))
	if out, err := io.ReadAll(io.LimitReader(flateReader, maxResponseBytes)); err == nil {
		_ = flateReader.Close()
		if trimmedOut := bytes.TrimSpace(out); bytes.HasPrefix(trimmedOut, []byte("<")) {
			return trimmedOut, nil
		}
	} else {
		_ = flateReader.Close()
	}

	// Zlib deflate fallback
	if zr, err := zlib.NewReader(bytes.NewReader(raw)); err == nil {
		defer zr.Close()
		if out, err := io.ReadAll(io.LimitReader(zr, maxResponseBytes)); err == nil {
			if trimmedOut := bytes.TrimSpace(out); bytes.HasPrefix(trimmedOut, []byte("<")) {
				return trimmedOut, nil
			}
		}
	}

	return nil, fmt.Errorf("unsupported bilibili danmaku payload encoding (%s)", contentEncoding)
}

func parseBilibiliDanmakuXML(data []byte) (CommentsResult, error) {
	cleaned := sanitizeXMLBytes(data)
	decoder := xml.NewDecoder(bytes.NewReader(cleaned))
	decoder.Strict = false

	type rawDanmu struct {
		Time  float64
		Mode  int
		Color string
		Text  string
		DMID  int64
	}

	var parsed []rawDanmu
	seenDMID := make(map[int64]struct{})
	hasRoot := false

	for {
		tok, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			if hasRoot {
				// Keep comments parsed before any trailing corruption
				break
			}
			return CommentsResult{}, fmt.Errorf("parse bilibili danmaku xml: %w", err)
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if start.Name.Local == "i" {
			hasRoot = true
			continue
		}
		if start.Name.Local != "d" {
			continue
		}
		hasRoot = true

		var pAttr string
		for _, attr := range start.Attr {
			if attr.Name.Local == "p" {
				pAttr = attr.Value
				break
			}
		}
		var text string
		if err := decoder.DecodeElement(&text, &start); err != nil {
			continue
		}
		text = strings.TrimSpace(text)
		if text == "" || pAttr == "" {
			continue
		}
		fields := strings.Split(pAttr, ",")
		if len(fields) < 4 {
			continue
		}
		seconds, err := strconv.ParseFloat(strings.TrimSpace(fields[0]), 64)
		if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 {
			continue
		}
		modeID, err := strconv.Atoi(strings.TrimSpace(fields[1]))
		if err != nil || modeID == 7 || modeID == 8 || modeID == 9 {
			continue
		}
		colorInt, err := strconv.ParseInt(strings.TrimSpace(fields[3]), 10, 64)
		if err != nil || colorInt < 0 || colorInt > 0xffffff {
			colorInt = 0xffffff
		}
		var dmid int64
		if len(fields) >= 8 {
			if id, err := strconv.ParseInt(strings.TrimSpace(fields[7]), 10, 64); err == nil && id > 0 {
				if _, dup := seenDMID[id]; dup {
					continue
				}
				seenDMID[id] = struct{}{}
				dmid = id
			}
		}

		parsed = append(parsed, rawDanmu{
			Time:  seconds,
			Mode:  converterMode(modeID),
			Color: fmt.Sprintf("#%06x", colorInt),
			Text:  text,
			DMID:  dmid,
		})
	}

	if !hasRoot {
		return CommentsResult{}, fmt.Errorf("invalid bilibili danmaku xml: missing root element")
	}

	sort.SliceStable(parsed, func(i, j int) bool {
		return parsed[i].Time < parsed[j].Time
	})

	comments := make([]Danmu, 0, len(parsed))
	for _, item := range parsed {
		comments = append(comments, Danmu{
			Time:  item.Time,
			Mode:  item.Mode,
			Color: item.Color,
			Text:  item.Text,
		})
	}
	return CommentsResult{
		Comments: comments,
		Count:    len(comments),
		Partial:  false,
	}, nil
}

func sanitizeXMLBytes(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for _, b := range data {
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			continue
		}
		out = append(out, b)
	}
	return out
}
