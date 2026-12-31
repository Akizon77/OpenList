package danmaku

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxSearchQueries             = 4
	defaultPublicPriorityTimeout = 2 * time.Second
	defaultSearchCacheTTL        = 30 * time.Minute
	defaultCommentsCacheTTL      = 6 * time.Hour
	defaultSearchCacheSize       = 512
	defaultCommentCacheSize      = 256
)

var (
	candidateSeasonPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bseason[\s._-]*(\d{1,2})\b`),
		regexp.MustCompile(`(?i)(\d{1,2})(?:st|nd|rd|th)[\s._-]*season\b`),
		regexp.MustCompile(`(?i)(?:^|[\s._-])s(\d{1,2})(?:$|[\s._-])`),
		regexp.MustCompile(`第\s*([0-9零〇一二两兩三四五六七八九十百]+)\s*[季期]`),
	}
	candidateEpisodePatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bS(\d{1,2})E(\d{1,3})\b`),
		regexp.MustCompile(`第\s*([0-9零〇一二两兩三四五六七八九十百]+)\s*[话話集回]`),
		regexp.MustCompile(`(?i)(?:^|[\s._\-\[\]()【】（）])(?:e|ep|episode)[\s._-]*(\d{1,3})(?:$|[\s._\-\[\]()【】（）])`),
	}
	leadingEpisodeNumberPattern = regexp.MustCompile(`^\s*#?(\d{1,3})(?:\s|[.:：\-_]|$)`)
	specialEpisodePattern       = regexp.MustCompile(`(?i)^\s*(?:S|SP|OVA|OAD|特别篇|特別篇|番外篇?)[\s._-]*(\d{1,3})(?:\s|$|[:：.\-_])`)
	candidateYearSuffixPattern  = regexp.MustCompile(`\s*[\(（\[](?:19|20)\d{2}[\)）\]]\s*$`)
)

type matchOptions struct {
	preferredFullTitle string
	episodeTitle       string
}

// EpisodeProvider abstracts an upstream danmaku metadata and comments provider.
type EpisodeProvider interface {
	SearchEpisodes(ctx context.Context, query string) ([]AnimeCandidate, error)
	Comments(ctx context.Context, episodeID int64) (CommentsResult, error)
}

// ServiceConfig configures a multi-source danmaku Service with caching and provider priority.
type ServiceConfig struct {
	PublicProvider        EpisodeProvider
	AnimekoProvider       EpisodeProvider
	DandanplayClient      *Client
	PublicFirst           bool
	PublicPriorityTimeout time.Duration
	SearchCacheTTL        time.Duration
	CommentsCacheTTL      time.Duration
}

type Service struct {
	client                *Client
	publicProvider        EpisodeProvider
	animekoProvider       EpisodeProvider
	publicFirst           bool
	publicPriorityTimeout time.Duration
	searchCacheTTL        time.Duration
	commentsCacheTTL      time.Duration
	searchCache           *ttlCache[[]AnimeCandidate]
	commentsCache         *ttlCache[CommentsResult]
}

func NewService(client *Client) *Service {
	return NewServiceWithConfig(ServiceConfig{
		DandanplayClient: client,
	})
}

// NewServiceWithConfig creates a danmaku Service that coordinates public APIs and Dandanplay
// fallbacks with in-memory TTL caching and singleflight deduplication.
func NewServiceWithConfig(cfg ServiceConfig) *Service {
	publicPriorityTimeout := cfg.PublicPriorityTimeout
	if publicPriorityTimeout <= 0 {
		publicPriorityTimeout = defaultPublicPriorityTimeout
	}
	searchTTL := cfg.SearchCacheTTL
	if searchTTL <= 0 {
		searchTTL = defaultSearchCacheTTL
	}
	commentsTTL := cfg.CommentsCacheTTL
	if commentsTTL <= 0 {
		commentsTTL = defaultCommentsCacheTTL
	}
	return &Service{
		client:                cfg.DandanplayClient,
		publicProvider:        cfg.PublicProvider,
		animekoProvider:       cfg.AnimekoProvider,
		publicFirst:           cfg.PublicFirst,
		publicPriorityTimeout: publicPriorityTimeout,
		searchCacheTTL:        searchTTL,
		commentsCacheTTL:      commentsTTL,
		searchCache:           newTTLCache[[]AnimeCandidate](defaultSearchCacheSize),
		commentsCache:         newTTLCache[CommentsResult](defaultCommentCacheSize),
	}
}

func (s *Service) Comments(ctx context.Context, episodeID int64) (*CommentsResult, error) {
	if s == nil || (s.client == nil && s.publicProvider == nil && s.animekoProvider == nil) {
		return nil, fmt.Errorf("danmaku service is not configured")
	}
	if episodeID <= 0 {
		return nil, fmt.Errorf("invalid episode id")
	}

	var provider EpisodeProvider
	var providerKey string
	switch {
	case IsAnimekoEpisodeID(episodeID):
		if s.animekoProvider == nil {
			return nil, fmt.Errorf("public animeko danmaku provider is not configured")
		}
		provider = s.animekoProvider
		providerKey = "animeko"
	case IsBilibiliEpisodeID(episodeID):
		if s.publicProvider == nil {
			return nil, fmt.Errorf("public bilibili danmaku provider is not configured")
		}
		provider = s.publicProvider
		providerKey = "bilibili"
	default:
		if s.client == nil {
			return nil, fmt.Errorf("danmaku api url is not configured")
		}
		provider = s.client
		providerKey = "dandanplay"
	}

	cacheKey := providerKey + ":" + strconv.FormatInt(episodeID, 10)
	result, err := s.commentsCache.GetOrLoad(
		ctx,
		cacheKey,
		s.commentsCacheTTL,
		func(res CommentsResult) bool { return !res.Partial && res.Count > 0 },
		func(loadCtx context.Context) (CommentsResult, error) {
			return provider.Comments(loadCtx, episodeID)
		},
	)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

type namedProvider struct {
	name     string
	provider EpisodeProvider
}

func (s *Service) orderedProviders() []namedProvider {
	var providers []namedProvider
	addPublic := func() {
		if s.publicProvider != nil {
			providers = append(providers, namedProvider{name: "public", provider: s.publicProvider})
		}
		if s.animekoProvider != nil {
			providers = append(providers, namedProvider{name: "animeko", provider: s.animekoProvider})
		}
	}
	addDandan := func() {
		if s.client != nil {
			providers = append(providers, namedProvider{name: "dandanplay", provider: s.client})
		}
	}
	if s.publicFirst {
		addPublic()
		addDandan()
	} else {
		addDandan()
		addPublic()
	}
	return providers
}

func (s *Service) Search(ctx context.Context, input SearchInput) (*SearchResult, error) {
	if s == nil {
		return nil, fmt.Errorf("danmaku service is not configured")
	}
	providers := s.orderedProviders()
	if len(providers) == 0 {
		return nil, fmt.Errorf("danmaku service is not configured")
	}

	media := input.Media
	if media == nil {
		media = &MediaMetadata{}
	}
	manual := ParseQuery(input.Query)
	ancestors := extractAncestorDirs(input.Path, media.ParentName)
	parsedMedia := parseMediaName(media.Name, ancestors)

	season := firstInt(manual.SeasonNumber, media.SeasonNumber, parsedMedia.SeasonNumber)
	episode := firstInt(manual.EpisodeNumber, media.EpisodeNumber, parsedMedia.EpisodeNumber)
	itemType := strings.ToLower(strings.TrimSpace(media.ItemType))
	isMovie := itemType == "movie"
	if isMovie {
		season = nil
		episode = nil
	}

	isStructured := isStructuredMedia(media)
	candidates := titleCandidates(media, parsedMedia, manual, isMovie, isStructured)
	episodeTitle := parsedMedia.EpisodeTitle
	if manual.Query != "" {
		episodeTitle = ""
	}

	baseSuggested := suggestedQuery(candidates, season, episode)
	if manual.Query != "" {
		baseSuggested = strings.TrimSpace(input.Query)
	}
	if len(candidates) == 0 {
		return &SearchResult{
			SuggestedQuery: baseSuggested,
			SeasonNumber:   season,
			EpisodeNumber:  episode,
			Status:         MatchStatusNotFound,
			Candidates:     []AnimeCandidate{},
		}, nil
	}

	var bestResult *SearchResult
	var lastErr error
	var succeededAny bool
	isManual := manual.Query != ""

	updateBest := func(res *SearchResult, err error) bool {
		if err != nil {
			lastErr = err
			return false
		}
		succeededAny = true
		if isAcceptedSearchResult(res, isManual) {
			return true
		}
		if bestResult == nil || (len(bestResult.Candidates) == 0 && len(res.Candidates) > 0) {
			bestResult = res
		}
		return false
	}

	runPublicGroup := func(hasFallback bool) (*SearchResult, error, bool) {
		switch {
		case s.publicProvider != nil && s.animekoProvider != nil:
			res, accepted, groupBest, groupErr, groupSucceeded := s.searchPublicParallel(
				ctx,
				namedProvider{name: "public", provider: s.publicProvider},
				namedProvider{name: "animeko", provider: s.animekoProvider},
				candidates,
				parsedMedia,
				manual,
				isMovie,
				season,
				episode,
				episodeTitle,
				baseSuggested,
				hasFallback,
			)
			if accepted {
				return res, nil, true
			}
			if ctx.Err() != nil {
				return nil, ctx.Err(), true
			}
			if groupSucceeded {
				succeededAny = true
			}
			if groupBest != nil && (bestResult == nil || (len(bestResult.Candidates) == 0 && len(groupBest.Candidates) > 0)) {
				bestResult = groupBest
			}
			if groupErr != nil {
				lastErr = groupErr
			}
			return nil, nil, false
		case s.publicProvider != nil:
			res, err := s.searchWithProvider(ctx, namedProvider{name: "public", provider: s.publicProvider}, candidates, parsedMedia, manual, isMovie, season, episode, episodeTitle, baseSuggested)
			if err != nil && ctx.Err() != nil {
				return nil, err, true
			}
			if updateBest(res, err) {
				return res, nil, true
			}
			return nil, nil, false
		case s.animekoProvider != nil:
			res, err := s.searchWithProvider(ctx, namedProvider{name: "animeko", provider: s.animekoProvider}, candidates, parsedMedia, manual, isMovie, season, episode, episodeTitle, baseSuggested)
			if err != nil && ctx.Err() != nil {
				return nil, err, true
			}
			if updateBest(res, err) {
				return res, nil, true
			}
			return nil, nil, false
		default:
			return nil, nil, false
		}
	}

	runDandan := func() (*SearchResult, error, bool) {
		if s.client == nil {
			return nil, nil, false
		}
		res, err := s.searchWithProvider(ctx, namedProvider{name: "dandanplay", provider: s.client}, candidates, parsedMedia, manual, isMovie, season, episode, episodeTitle, baseSuggested)
		if err != nil && ctx.Err() != nil {
			return nil, err, true
		}
		if updateBest(res, err) {
			return res, nil, true
		}
		return nil, nil, false
	}

	if s.publicFirst {
		if res, err, done := runPublicGroup(s.client != nil); done {
			return res, err
		}
		if res, err, done := runDandan(); done {
			return res, err
		}
	} else {
		if res, err, done := runDandan(); done {
			return res, err
		}
		if res, err, done := runPublicGroup(false); done {
			return res, err
		}
	}

	if bestResult != nil && len(bestResult.Candidates) > 0 {
		return bestResult, nil
	}
	if lastErr != nil && !succeededAny {
		return nil, lastErr
	}
	if bestResult != nil {
		// If a secondary provider failed (e.g. 429) while primary found nothing, surface the error
		// only when primary was public and fallback failed so operators can diagnose rate limits.
		if lastErr != nil && len(providers) > 1 {
			return nil, lastErr
		}
		return bestResult, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return &SearchResult{
		SuggestedQuery: baseSuggested,
		SeasonNumber:   season,
		EpisodeNumber:  episode,
		Status:         MatchStatusNotFound,
		Candidates:     []AnimeCandidate{},
	}, nil
}

func isAcceptedSearchResult(res *SearchResult, isManual bool) bool {
	if res == nil {
		return false
	}
	if res.Status == MatchStatusMatched || res.Status == MatchStatusAmbiguous {
		return true
	}
	return isManual && len(res.Candidates) > 0
}

type providerSearchOutcome struct {
	res *SearchResult
	err error
}

// searchPublicParallel queries Bilibili and Animeko concurrently while giving Bilibili
// a bounded priority window (default 2s). If Bilibili matches before the window expires
// it wins immediately; if Bilibili misses or exceeds the priority window, Animeko's
// match is returned immediately without waiting on a slow Bilibili response.
func (s *Service) searchPublicParallel(
	ctx context.Context,
	biliProvider namedProvider,
	animekoProvider namedProvider,
	candidates []string,
	parsedMedia parsedName,
	manual parsedName,
	isMovie bool,
	season, episode *int,
	episodeTitle string,
	baseSuggested string,
	hasFallback bool,
) (acceptedRes *SearchResult, accepted bool, bestPartial *SearchResult, groupErr error, succeeded bool) {
	isManual := manual.Query != ""

	biliCtx, biliCancel := context.WithCancel(ctx)
	defer biliCancel()
	aniCtx, aniCancel := context.WithCancel(ctx)
	defer aniCancel()

	biliCh := make(chan providerSearchOutcome, 1)
	aniCh := make(chan providerSearchOutcome, 1)

	go func() {
		res, err := s.searchWithProvider(biliCtx, biliProvider, candidates, parsedMedia, manual, isMovie, season, episode, episodeTitle, baseSuggested)
		biliCh <- providerSearchOutcome{res: res, err: err}
	}()
	go func() {
		res, err := s.searchWithProvider(aniCtx, animekoProvider, candidates, parsedMedia, manual, isMovie, season, episode, episodeTitle, baseSuggested)
		aniCh <- providerSearchOutcome{res: res, err: err}
	}()

	priorityTimer := time.NewTimer(s.publicPriorityTimeout)
	defer priorityTimer.Stop()

	var (
		biliDone        bool
		biliOut         providerSearchOutcome
		aniDone         bool
		aniOut          providerSearchOutcome
		priorityExpired bool
	)

loop:
	for !(biliDone && aniDone) {
		var timerCh <-chan time.Time
		if !priorityExpired && !biliDone {
			timerCh = priorityTimer.C
		}

		select {
		case out := <-biliCh:
			biliDone = true
			biliOut = out
			if out.err == nil && isAcceptedSearchResult(out.res, isManual) {
				return out.res, true, nil, nil, true
			}
			if aniDone && aniOut.err == nil && isAcceptedSearchResult(aniOut.res, isManual) {
				return aniOut.res, true, nil, nil, true
			}

		case out := <-aniCh:
			aniDone = true
			aniOut = out
			if out.err == nil && isAcceptedSearchResult(out.res, isManual) && (biliDone || priorityExpired) {
				return out.res, true, nil, nil, true
			}
			if priorityExpired && !biliDone && hasFallback {
				break loop
			}

		case <-timerCh:
			priorityExpired = true
			if aniDone {
				if aniOut.err == nil && isAcceptedSearchResult(aniOut.res, isManual) {
					return aniOut.res, true, nil, nil, true
				}
				if hasFallback {
					break loop
				}
			}

		case <-ctx.Done():
			return nil, false, nil, ctx.Err(), false
		}
	}

	if biliDone && biliOut.err == nil {
		succeeded = true
		bestPartial = biliOut.res
	}
	if aniDone && aniOut.err == nil {
		succeeded = true
		if bestPartial == nil || (len(bestPartial.Candidates) == 0 && aniOut.res != nil && len(aniOut.res.Candidates) > 0) {
			bestPartial = aniOut.res
		}
	}
	if !succeeded {
		if aniDone && aniOut.err != nil {
			groupErr = aniOut.err
		} else if biliDone && biliOut.err != nil {
			groupErr = biliOut.err
		}
	}
	return nil, false, bestPartial, groupErr, succeeded
}

func (s *Service) searchWithProvider(
	ctx context.Context,
	np namedProvider,
	candidates []string,
	parsedMedia parsedName,
	manual parsedName,
	isMovie bool,
	season, episode *int,
	episodeTitle string,
	baseSuggested string,
) (*SearchResult, error) {
	result := &SearchResult{
		SuggestedQuery: baseSuggested,
		SeasonNumber:   season,
		EpisodeNumber:  episode,
		Status:         MatchStatusNotFound,
		Candidates:     []AnimeCandidate{},
	}

	seenTitles := make(map[string]struct{})
	queriedCount := 0
	hadAnyCandidates := false
	for _, title := range candidates {
		normalizedTitle := strings.TrimSpace(title)
		key := strings.ToLower(normalizedTitle)
		if normalizedTitle == "" {
			continue
		}
		if _, ok := seenTitles[key]; ok {
			continue
		}
		if queriedCount >= maxSearchQueries {
			break
		}
		seenTitles[key] = struct{}{}
		if queriedCount > 0 {
			result.FallbackQueries = append(result.FallbackQueries, normalizedTitle)
		}
		queriedCount++

		upstreamCandidates, err := s.searchProviderCached(ctx, np, normalizedTitle)
		if err != nil {
			return nil, err
		}
		if len(upstreamCandidates) == 0 {
			continue
		}

		opts := matchOptions{
			preferredFullTitle: resolvePreferredFullTitle(normalizedTitle, parsedMedia),
			episodeTitle:       episodeTitle,
		}
		status, match, episodeID := selectMatchWithOptions(upstreamCandidates, normalizedTitle, isMovie, season, episode, opts)
		if status != MatchStatusNotFound || !hadAnyCandidates {
			hadAnyCandidates = true
			result.Query = normalizedTitle
			result.Candidates = upstreamCandidates
			result.Status = status
			result.Match = match
			result.EpisodeID = episodeID
			if manual.Query == "" {
				result.SuggestedQuery = suggestedQuery([]string{normalizedTitle}, season, episode)
			}
		}
		if status != MatchStatusNotFound {
			return result, nil
		}
	}

	return result, nil
}

func (s *Service) searchProviderCached(ctx context.Context, np namedProvider, query string) ([]AnimeCandidate, error) {
	cacheKey := np.name + ":" + strings.ToLower(strings.TrimSpace(query))
	return s.searchCache.GetOrLoad(
		ctx,
		cacheKey,
		s.searchCacheTTL,
		func(items []AnimeCandidate) bool { return len(items) > 0 },
		func(loadCtx context.Context) ([]AnimeCandidate, error) {
			return np.provider.SearchEpisodes(loadCtx, query)
		},
	)
}

func isStructuredMedia(media *MediaMetadata) bool {
	if media == nil {
		return false
	}
	return strings.TrimSpace(media.ItemType) != "" ||
		strings.TrimSpace(media.ItemID) != "" ||
		strings.TrimSpace(media.SeriesName) != "" ||
		strings.TrimSpace(media.OriginalTitle) != ""
}

func resolvePreferredFullTitle(normalizedTitle string, parsed parsedName) string {
	if parsed.EpisodeTitle == "" || len(parsed.Queries) < 2 {
		return ""
	}
	if !strings.EqualFold(normalizedTitle, parsed.Queries[0]) {
		return ""
	}
	second := parsed.Queries[1]
	normFirst := normalizeMatchTitle(normalizedTitle)
	normSecond := normalizeMatchTitle(second)
	normEp := normalizeMatchTitle(parsed.EpisodeTitle)
	if normFirst != "" && normEp != "" && strings.HasPrefix(normSecond, normFirst) && strings.Contains(normSecond, normEp) {
		return second
	}
	return ""
}

func titleCandidates(media *MediaMetadata, parsed parsedName, manual parsedName, isMovie, isStructured bool) []string {
	if manual.Query != "" {
		return []string{manual.Query}
	}
	var candidates []string
	if isStructured {
		if isMovie {
			candidates = append(candidates, media.Name, media.OriginalTitle)
		} else {
			candidates = append(candidates, media.SeriesName, media.OriginalTitle, media.Name)
		}
		candidates = append(candidates, parsed.Queries...)
		return candidates
	}

	candidates = append(candidates, parsed.Queries...)
	if len(candidates) == 0 {
		baseName := strings.TrimSpace(media.Name)
		if ext := filepath.Ext(baseName); ext != "" {
			baseName = strings.TrimSpace(strings.TrimSuffix(baseName, ext))
		}
		if baseName != "" {
			candidates = append(candidates, baseName)
		}
	}
	return candidates
}

func suggestedQuery(candidates []string, season, episode *int) string {
	var title string
	for _, candidate := range candidates {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			title = trimmed
			break
		}
	}
	if code := FormatEpisodeCode(season, episode); code != "" {
		title += " " + code
	}
	return strings.TrimSpace(title)
}

func selectMatch(candidates []AnimeCandidate, requestedTitle string, isMovie bool, season, episode *int) (string, *MatchedEpisode, int64) {
	return selectMatchWithOptions(candidates, requestedTitle, isMovie, season, episode, matchOptions{})
}

func selectMatchWithOptions(candidates []AnimeCandidate, requestedTitle string, isMovie bool, season, episode *int, opts matchOptions) (string, *MatchedEpisode, int64) {
	type candidateMatch struct {
		score   int
		anime   AnimeCandidate
		episode EpisodeCandidate
	}
	var matches []candidateMatch
	seenEpisodes := make(map[int64]struct{})

	for _, candidate := range candidates {
		if candidate.AnimeID <= 0 || len(candidate.Episodes) == 0 {
			continue
		}
		score := candidateTitleScore(requestedTitle, candidate)
		if score == 0 {
			continue
		}
		if opts.preferredFullTitle != "" && candidateTitleScore(opts.preferredFullTitle, candidate) == 100 {
			score = 120
		}

		candidateSeason := extractCandidateSeason(candidate.AnimeTitle)
		if !seasonCompatible(season, candidateSeason) {
			continue
		}

		var episodeIndex = -1
		if isMovie {
			episodeIndex = 0
		} else {
			episodeIndex = findEpisodeIndex(candidate.Episodes, season, episode, opts.episodeTitle)
		}
		if episodeIndex < 0 || episodeIndex >= len(candidate.Episodes) {
			continue
		}
		matchedEpisode := candidate.Episodes[episodeIndex]
		if matchedEpisode.EpisodeID <= 0 {
			continue
		}
		key := matchedEpisode.EpisodeID
		if _, ok := seenEpisodes[key]; ok {
			continue
		}
		seenEpisodes[key] = struct{}{}
		matches = append(matches, candidateMatch{
			score:   score,
			anime:   candidate,
			episode: matchedEpisode,
		})
	}

	if len(matches) == 1 {
		return matchResult(matches[0].anime, matches[0].episode)
	}
	if len(matches) == 0 {
		return MatchStatusNotFound, nil, 0
	}

	bestScore := matches[0].score
	for _, match := range matches[1:] {
		if match.score > bestScore {
			bestScore = match.score
		}
	}
	var best []candidateMatch
	for _, match := range matches {
		if match.score == bestScore {
			best = append(best, match)
		}
	}
	if len(best) == 1 && bestScore >= 80 {
		return matchResult(best[0].anime, best[0].episode)
	}
	if len(best) > 1 && bestScore >= 80 && opts.episodeTitle != "" {
		normEpTitle := normalizeMatchTitle(opts.episodeTitle)
		if utf8.RuneCountInString(normEpTitle) >= 2 {
			var epMatched []candidateMatch
			for _, m := range best {
				if episodeTitleMatches(m.episode.EpisodeTitle, normEpTitle) {
					epMatched = append(epMatched, m)
				}
			}
			if len(epMatched) == 1 {
				return matchResult(epMatched[0].anime, epMatched[0].episode)
			}
		}
	}
	return MatchStatusAmbiguous, nil, 0
}

func matchResult(anime AnimeCandidate, episode EpisodeCandidate) (string, *MatchedEpisode, int64) {
	return MatchStatusMatched, &MatchedEpisode{
		AnimeID:         anime.AnimeID,
		AnimeTitle:      anime.AnimeTitle,
		AnimeType:       anime.Type,
		TypeDescription: anime.TypeDescription,
		EpisodeID:       episode.EpisodeID,
		EpisodeTitle:    episode.EpisodeTitle,
	}, episode.EpisodeID
}

func candidateTitleScore(requested string, candidate AnimeCandidate) int {
	best := titleScore(requested, candidate.AnimeTitle)
	for _, alias := range candidate.Aliases {
		if score := titleScore(requested, alias); score > best {
			best = score
		}
	}
	return best
}

func titleScore(requested, candidate string) int {
	requestedNorm := normalizeMatchTitle(stripSeasonSuffix(requested))
	candidateNorm := normalizeMatchTitle(stripSeasonSuffix(candidate))
	if requestedNorm == "" || candidateNorm == "" {
		return 0
	}
	if requestedNorm == candidateNorm {
		return 100
	}
	requestedCompact := strings.ReplaceAll(requestedNorm, " ", "")
	candidateCompact := strings.ReplaceAll(candidateNorm, " ", "")
	if requestedCompact != "" && requestedCompact == candidateCompact {
		return 100
	}
	if strings.HasPrefix(candidateNorm, requestedNorm) || strings.HasPrefix(requestedNorm, candidateNorm) {
		return 80
	}
	if minRuneCount(requestedCompact, candidateCompact) >= 2 &&
		(strings.HasPrefix(candidateCompact, requestedCompact) || strings.HasPrefix(requestedCompact, candidateCompact)) {
		return 80
	}
	return 0
}

func minRuneCount(a, b string) int {
	ca := utf8.RuneCountInString(a)
	cb := utf8.RuneCountInString(b)
	if ca < cb {
		return ca
	}
	return cb
}

func normalizeMatchTitle(value string) string {
	var builder strings.Builder
	lastSpace := false
	for _, r := range strings.ToLower(value) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			builder.WriteRune(r)
			lastSpace = false
			continue
		}
		if !lastSpace {
			builder.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.Join(strings.Fields(builder.String()), " ")
}

func stripSeasonSuffix(value string) string {
	value = candidateYearSuffixPattern.ReplaceAllString(value, " ")
	for _, pattern := range candidateSeasonPatterns {
		value = pattern.ReplaceAllString(value, " ")
	}
	value = candidateYearSuffixPattern.ReplaceAllString(value, " ")
	return strings.TrimSpace(value)
}

func extractCandidateSeason(title string) *int {
	title = strings.TrimSpace(biliRegionSuffixRegexp.ReplaceAllString(title, ""))
	for _, pattern := range candidateSeasonPatterns {
		match := pattern.FindStringSubmatch(title)
		if len(match) < 2 {
			continue
		}
		if number := chineseNumberPointer(match[1]); number != nil {
			return number
		}
	}
	return nil
}

func seasonCompatible(requested, candidate *int) bool {
	if requested == nil {
		return true
	}
	if *requested == 0 {
		return true
	}
	if candidate == nil {
		return *requested == 1
	}
	return *requested == *candidate
}

func findEpisodeIndex(episodes []EpisodeCandidate, season, episode *int, episodeTitle string) int {
	normEpTitle := normalizeMatchTitle(episodeTitle)
	hasTitleHint := utf8.RuneCountInString(normEpTitle) >= 2

	if episode == nil {
		if len(episodes) == 1 {
			return 0
		}
		if hasTitleHint {
			matchedIdx := -1
			matchCount := 0
			for index, candidate := range episodes {
				if episodeTitleMatches(candidate.EpisodeTitle, normEpTitle) {
					matchedIdx = index
					matchCount++
				}
			}
			if matchCount == 1 {
				return matchedIdx
			}
		}
		return -1
	}

	requestedEpisode := *episode
	if season != nil && *season == 0 {
		var specialMatches []int
		for index, candidate := range episodes {
			match := specialEpisodePattern.FindStringSubmatch(strings.TrimSpace(candidate.EpisodeTitle))
			if len(match) < 2 {
				continue
			}
			if number, err := strconv.Atoi(match[1]); err == nil && number == requestedEpisode {
				specialMatches = append(specialMatches, index)
			}
		}
		if len(specialMatches) > 0 {
			return pickBestEpisodeIndex(episodes, specialMatches, normEpTitle, hasTitleHint)
		}
	}

	var matchedIndices []int
	anyExplicit := false
	for index, candidate := range episodes {
		nums := extractEpisodeNumbers(candidate.EpisodeTitle)
		if len(nums) > 0 {
			anyExplicit = true
		}
		for _, number := range nums {
			if number == requestedEpisode {
				matchedIndices = append(matchedIndices, index)
				break
			}
		}
	}
	if len(matchedIndices) > 0 {
		return pickBestEpisodeIndex(episodes, matchedIndices, normEpTitle, hasTitleHint)
	}

	if !anyExplicit {
		for index, candidate := range episodes {
			if m := leadingEpisodeNumberPattern.FindStringSubmatch(candidate.EpisodeTitle); len(m) >= 2 {
				if num, err := strconv.Atoi(m[1]); err == nil && num == requestedEpisode {
					matchedIndices = append(matchedIndices, index)
				}
			}
		}
		if len(matchedIndices) > 0 {
			return pickBestEpisodeIndex(episodes, matchedIndices, normEpTitle, hasTitleHint)
		}
	}

	if requestedEpisode == 1 && len(episodes) > 0 {
		if len(extractEpisodeNumbers(episodes[0].EpisodeTitle)) == 0 &&
			!leadingEpisodeNumberPattern.MatchString(episodes[0].EpisodeTitle) {
			return 0
		}
	}
	return -1
}

func pickBestEpisodeIndex(episodes []EpisodeCandidate, indices []int, normEpTitle string, hasTitleHint bool) int {
	if len(indices) == 1 || !hasTitleHint {
		return indices[0]
	}
	for _, idx := range indices {
		if episodeTitleMatches(episodes[idx].EpisodeTitle, normEpTitle) {
			return idx
		}
	}
	return indices[0]
}

func episodeTitleMatches(candidateTitle, normEpTitle string) bool {
	normCand := normalizeMatchTitle(candidateTitle)
	if normCand == "" || normEpTitle == "" {
		return false
	}
	if normCand == normEpTitle || strings.Contains(normCand, normEpTitle) {
		return true
	}
	if utf8.RuneCountInString(normCand) >= 2 && strings.Contains(normEpTitle, normCand) {
		return true
	}
	return false
}

func extractEpisodeNumbers(title string) []int {
	var numbers []int
	for _, pattern := range candidateEpisodePatterns {
		for _, match := range pattern.FindAllStringSubmatch(title, -1) {
			if len(match) < 2 {
				continue
			}
			value := match[len(match)-1]
			if number := chineseNumberPointer(value); number != nil {
				numbers = append(numbers, *number)
			}
		}
	}
	return numbers
}

func firstInt(values ...*int) *int {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}
