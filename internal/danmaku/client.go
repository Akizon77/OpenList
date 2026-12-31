package danmaku

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultTimeout           = 15 * time.Second
	maxResponseBytes         = 64 << 20
	relatedConcurrency       = 4
	defaultRateLimitCooldown = 60 * time.Second
	minRateLimitCooldown     = 10 * time.Second
	maxRateLimitCooldown     = 10 * time.Minute
)

type apiResponse struct {
	Success      *bool  `json:"success"`
	ErrorCode    int    `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
}

type searchResponse struct {
	apiResponse
	Animes []animeResponse `json:"animes"`
}

type animeResponse struct {
	AnimeID         int64             `json:"animeId"`
	AnimeTitle      string            `json:"animeTitle"`
	Type            string            `json:"type"`
	TypeDescription string            `json:"typeDescription"`
	Episodes        []episodeResponse `json:"episodes"`
}

type episodeResponse struct {
	EpisodeID    int64  `json:"episodeId"`
	EpisodeTitle string `json:"episodeTitle"`
}

type commentResponse struct {
	apiResponse
	Count    int               `json:"count"`
	Comments []Comment         `json:"comments"`
	Relateds []json.RawMessage `json:"relateds"`
}

// ClientConfig configures a Dandanplay-compatible Client with one or more fallback base URLs
// and optional AppId/AppSecret credentials for official Dandanplay API signing.
type ClientConfig struct {
	BaseURLs  []string
	AppID     string
	AppSecret string
}

// RateLimitError is returned when an upstream Dandanplay endpoint reports HTTP 429 or
// errorCode 429 and enters cooldown.
type RateLimitError struct {
	Endpoint   string
	RetryAfter time.Duration
	Message    string
}

func (e *RateLimitError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("danmaku upstream %s rate limited (retry after %s): %s", e.Endpoint, e.RetryAfter.Round(time.Second), e.Message)
	}
	return fmt.Sprintf("danmaku upstream %s rate limited (retry after %s)", e.Endpoint, e.RetryAfter.Round(time.Second))
}

type upstreamEndpoint struct {
	baseURL       string
	cooldownUntil time.Time
	lastRateMsg   string
}

type Client struct {
	endpoints []*upstreamEndpoint
	client    *http.Client
	appID     string
	appSecret string
	mu        sync.Mutex
	now       func() time.Time
}

// ParseBaseURLs splits a comma-, semicolon-, or newline-separated list of base URLs into
// trimmed, deduplicated entries while preserving order.
func ParseBaseURLs(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	})
	var urls []string
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimRight(strings.TrimSpace(part), "/")
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		urls = append(urls, trimmed)
	}
	return urls
}

func cloneHTTPClient(httpClient *http.Client) *http.Client {
	if httpClient == nil {
		return &http.Client{Timeout: defaultTimeout}
	}
	copied := *httpClient
	if copied.Timeout <= 0 || copied.Timeout > defaultTimeout {
		copied.Timeout = defaultTimeout
	}
	return &copied
}

func NewClient(baseURL string, httpClient *http.Client) (*Client, error) {
	return NewClientWithConfig(ClientConfig{
		BaseURLs: ParseBaseURLs(baseURL),
	}, httpClient)
}

// NewClientWithConfig creates a Dandanplay-compatible client supporting multi-endpoint fallback,
// per-endpoint 429 cooldowns, and optional AppId/AppSecret signature headers.
func NewClientWithConfig(cfg ClientConfig, httpClient *http.Client) (*Client, error) {
	rawURLs := cfg.BaseURLs
	if len(rawURLs) == 0 {
		return nil, fmt.Errorf("invalid danmaku api url: empty")
	}
	endpoints := make([]*upstreamEndpoint, 0, len(rawURLs))
	seen := make(map[string]struct{}, len(rawURLs))
	for _, raw := range rawURLs {
		baseURL := strings.TrimRight(strings.TrimSpace(raw), "/")
		if baseURL == "" {
			continue
		}
		if _, exists := seen[baseURL]; exists {
			continue
		}
		parsed, err := url.Parse(baseURL)
		if err != nil {
			return nil, fmt.Errorf("invalid danmaku api url: %w", err)
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return nil, fmt.Errorf("invalid danmaku api url scheme %q", parsed.Scheme)
		}
		if parsed.Host == "" {
			return nil, fmt.Errorf("invalid danmaku api url host")
		}
		seen[baseURL] = struct{}{}
		endpoints = append(endpoints, &upstreamEndpoint{baseURL: baseURL})
	}
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("invalid danmaku api url: empty")
	}
	return &Client{
		endpoints: endpoints,
		client:    cloneHTTPClient(httpClient),
		appID:     strings.TrimSpace(cfg.AppID),
		appSecret: strings.TrimSpace(cfg.AppSecret),
		now:       time.Now,
	}, nil
}

func (c *Client) SearchEpisodes(ctx context.Context, query string) ([]AnimeCandidate, error) {
	var result searchResponse
	params := url.Values{}
	params.Set("anime", query)
	if err := c.getJSON(ctx, "/api/v2/search/episodes", params, &result); err != nil {
		return nil, err
	}
	candidates := make([]AnimeCandidate, 0, len(result.Animes))
	for _, anime := range result.Animes {
		candidate := AnimeCandidate{
			AnimeID:         anime.AnimeID,
			AnimeTitle:      anime.AnimeTitle,
			Type:            anime.Type,
			TypeDescription: anime.TypeDescription,
			Episodes:        make([]EpisodeCandidate, 0, len(anime.Episodes)),
		}
		for _, episode := range anime.Episodes {
			candidate.Episodes = append(candidate.Episodes, EpisodeCandidate{
				EpisodeID:    episode.EpisodeID,
				EpisodeTitle: episode.EpisodeTitle,
			})
		}
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

func (c *Client) Comments(ctx context.Context, episodeID int64) (CommentsResult, error) {
	if episodeID <= 0 {
		return CommentsResult{}, fmt.Errorf("invalid episode id")
	}
	ctx, cancel := context.WithTimeout(ctx, defaultTimeout)
	defer cancel()
	params := url.Values{}
	params.Set("withRelated", "true")
	params.Set("chConvert", "0")
	var main commentResponse
	if err := c.getJSON(ctx, "/api/v2/comment/"+strconv.FormatInt(episodeID, 10), params, &main); err != nil {
		return CommentsResult{}, err
	}

	comments := append([]Comment(nil), main.Comments...)
	partial := false

	related := append([]json.RawMessage(nil), main.Relateds...)
	if len(related) == 0 {
		var relatedResponse commentResponse
		if err := c.getJSON(ctx, "/api/v2/related/"+strconv.FormatInt(episodeID, 10), nil, &relatedResponse); err == nil {
			related = relatedResponse.Relateds
		}
	}

	sources := decodeRelatedSources(related)
	if len(sources) > 0 {
		results := make([][]Comment, len(sources))
		semaphore := make(chan struct{}, relatedConcurrency)
		var wg sync.WaitGroup
		var mu sync.Mutex
		for i, source := range sources {
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case semaphore <- struct{}{}:
					defer func() { <-semaphore }()
				case <-ctx.Done():
					mu.Lock()
					partial = true
					mu.Unlock()
					return
				}

				params := url.Values{}
				params.Set("chConvert", "0")
				params.Set("url", source)
				var response commentResponse
				if err := c.getJSON(ctx, "/api/v2/extcomment", params, &response); err != nil {
					mu.Lock()
					partial = true
					mu.Unlock()
					return
				}
				results[i] = response.Comments
			}()
		}
		wg.Wait()
		for _, result := range results {
			comments = append(comments, result...)
		}
	}

	converted := convertComments(comments)
	return CommentsResult{
		Comments: converted,
		Count:    len(converted),
		Partial:  partial,
	}, nil
}

func (c *Client) getJSON(ctx context.Context, endpoint string, params url.Values, out any) error {
	now := c.now()
	var lastErr error
	var cooldownErr error

	for _, ep := range c.endpoints {
		if remaining, msg, inCooldown := c.endpointCooldown(ep, now); inCooldown {
			cooldownErr = &RateLimitError{
				Endpoint:   ep.baseURL,
				RetryAfter: remaining,
				Message:    msg,
			}
			continue
		}
		err := c.getJSONFromEndpoint(ctx, ep, endpoint, params, out)
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return err
		}
	}
	if lastErr != nil {
		return lastErr
	}
	if cooldownErr != nil {
		return cooldownErr
	}
	return fmt.Errorf("danmaku upstream unavailable")
}

func (c *Client) getJSONFromEndpoint(ctx context.Context, ep *upstreamEndpoint, endpoint string, params url.Values, out any) error {
	requestCtx, cancel := context.WithTimeout(ctx, defaultTimeout)
	defer cancel()

	requestURL, err := endpointURLFor(ep.baseURL, endpoint, params)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, requestURL, nil)
	if err != nil {
		return err
	}
	applyBrowserHeaders(req, browserHeaderOptions{Accept: browserAcceptJSON})
	c.signRequest(req, endpoint)

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("danmaku upstream request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read danmaku upstream response: %w", err)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		now := c.now()
		cooldown := parseRetryAfter(resp.Header.Get("Retry-After"), now)
		msg := responseSnippet(body)
		c.markCooldown(ep, now.Add(cooldown), msg)
		return &RateLimitError{Endpoint: ep.baseURL, RetryAfter: cooldown, Message: msg}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("danmaku upstream returned status %d: %s", resp.StatusCode, responseSnippet(body))
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("danmaku upstream response is too large")
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode danmaku upstream response: %w", err)
	}
	if response, ok := out.(interface{ apiStatus() apiResponse }); ok {
		status := response.apiStatus()
		if status.Success != nil && !*status.Success {
			if status.ErrorCode == http.StatusTooManyRequests {
				now := c.now()
				cooldown := parseRetryAfter(resp.Header.Get("Retry-After"), now)
				c.markCooldown(ep, now.Add(cooldown), status.ErrorMessage)
				return &RateLimitError{Endpoint: ep.baseURL, RetryAfter: cooldown, Message: status.ErrorMessage}
			}
			return fmt.Errorf("danmaku upstream error %d: %s", status.ErrorCode, status.ErrorMessage)
		}
	}
	return nil
}

func (c *Client) signRequest(req *http.Request, endpoint string) {
	if c.appID == "" || c.appSecret == "" {
		return
	}
	ts := strconv.FormatInt(c.now().UTC().Unix(), 10)
	sum := sha256.Sum256([]byte(c.appID + ts + endpoint + c.appSecret))
	req.Header.Set("X-AppId", c.appID)
	req.Header.Set("X-Timestamp", ts)
	req.Header.Set("X-Signature", base64.StdEncoding.EncodeToString(sum[:]))
}

func (c *Client) endpointCooldown(ep *upstreamEndpoint, now time.Time) (time.Duration, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Before(ep.cooldownUntil) {
		return ep.cooldownUntil.Sub(now), ep.lastRateMsg, true
	}
	return 0, "", false
}

func (c *Client) markCooldown(ep *upstreamEndpoint, until time.Time, msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ep.cooldownUntil = until
	ep.lastRateMsg = msg
}

func parseRetryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return defaultRateLimitCooldown
	}
	var d time.Duration
	if secs, err := strconv.ParseInt(header, 10, 64); err == nil {
		d = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(header); err == nil {
		d = t.Sub(now)
	} else {
		return defaultRateLimitCooldown
	}
	if d < minRateLimitCooldown {
		return minRateLimitCooldown
	}
	if d > maxRateLimitCooldown {
		return maxRateLimitCooldown
	}
	return d
}

func endpointURLFor(baseURL, endpoint string, params url.Values) (string, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	basePath := strings.TrimRight(base.Path, "/")
	epPath := "/" + strings.TrimLeft(strings.TrimSpace(endpoint), "/")
	base.Path = basePath + epPath
	base.RawPath = ""
	base.RawQuery = params.Encode()
	return base.String(), nil
}

func responseSnippet(body []byte) string {
	const limit = 512
	snippet := strings.TrimSpace(string(body))
	runes := []rune(snippet)
	if len(runes) <= limit {
		return snippet
	}
	return string(runes[:limit])
}

func decodeRelatedSources(raws []json.RawMessage) []string {
	var sources []string
	seen := make(map[string]struct{})
	for _, raw := range raws {
		var source string
		if err := json.Unmarshal(raw, &source); err != nil {
			var object struct {
				URL string `json:"url"`
			}
			if err := json.Unmarshal(raw, &object); err != nil {
				continue
			}
			source = object.URL
		}
		source = strings.TrimSpace(source)
		if source == "" {
			continue
		}
		if _, ok := seen[source]; ok {
			continue
		}
		seen[source] = struct{}{}
		sources = append(sources, source)
	}
	return sources
}

func convertComments(raw []Comment) []Danmu {
	seen := make(map[string]struct{}, len(raw))
	result := make([]Danmu, 0, len(raw))
	for _, comment := range raw {
		parts := strings.Split(comment.P, ",")
		if len(parts) < 3 {
			continue
		}
		timestamp, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
		if err != nil || timestamp < 0 {
			continue
		}
		modeID, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
		colorValue, err := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
		if err != nil || colorValue < 0 || colorValue > 0xffffff {
			colorValue = 0xffffff
		}
		text := strings.TrimSpace(comment.M)
		if text == "" {
			continue
		}
		key := strconv.FormatInt(comment.CID, 10)
		if comment.CID == 0 {
			key = comment.P + "\x00" + comment.M
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, Danmu{
			Text:  text,
			Mode:  converterMode(modeID),
			Color: fmt.Sprintf("#%06x", colorValue),
			Time:  timestamp,
		})
	}
	sort.SliceStable(result, func(i, j int) bool {
		return result[i].Time < result[j].Time
	})
	return result
}

func converterMode(modeID int) int {
	switch modeID {
	case 4:
		return 2
	case 5:
		return 1
	default:
		return 0
	}
}

func (r apiResponse) apiStatus() apiResponse {
	return r
}
