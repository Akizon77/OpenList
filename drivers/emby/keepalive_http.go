package emby

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	ka "github.com/OpenListTeam/OpenList/v4/internal/keepalive"
)

const (
	keepaliveDeviceID      = "mahiro-keepalive"
	keepaliveHeadTimeout   = 5 * time.Second
	keepaliveProbeTimeout  = 10 * time.Second
	keepaliveMaxRedirects  = 10
	keepaliveMaxErrorBytes = 512
	ticksPerSecond         = int64(10_000_000)
)

var keepaliveAuthQueryKeys = map[string]struct{}{
	"api_key":              {},
	"x-emby-token":         {},
	"x-mediabrowser-token": {},
}

func (d *Emby) httpClient() *http.Client {
	if d.client != nil {
		return d.client
	}
	return base.HttpClient
}

func (d *Emby) keepaliveHTTPClient(allowExternalRedirect bool) *http.Client {
	baseClient := d.httpClient()
	cloned := *baseClient
	serverURL, _ := url.Parse(strings.TrimRight(strings.TrimSpace(d.URL), "/"))
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= keepaliveMaxRedirects {
			return fmt.Errorf("stopped after %d redirects", keepaliveMaxRedirects)
		}
		scheme := strings.ToLower(req.URL.Scheme)
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("unsupported redirect scheme %q", req.URL.Scheme)
		}
		req.Header.Del("Referer")
		if sameOrigin(serverURL, req.URL) {
			return nil
		}
		if !allowExternalRedirect {
			return errors.New("external redirect refused")
		}
		// Strip all Emby credentials before contacting any third-party origin.
		stripAuthHeaders(req.Header)
		stripAuthParams(req.URL)
		return nil
	}
	return &cloned
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	sa := strings.ToLower(a.Scheme)
	sb := strings.ToLower(b.Scheme)
	if sa == "" || sa != sb {
		return false
	}
	return normalizedHostPort(a.Host, sa) == normalizedHostPort(b.Host, sb)
}

func normalizedHostPort(host, scheme string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	parsedHost, port, err := net.SplitHostPort(h)
	if err != nil {
		parsedHost = h
		port = ""
	}
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return net.JoinHostPort(parsedHost, port)
}

func stripAuthHeaders(h http.Header) {
	for _, key := range []string{
		"Authorization",
		"X-Emby-Authorization",
		"X-Emby-Token",
		"X-MediaBrowser-Token",
		"Cookie",
		"Referer",
	} {
		h.Del(key)
	}
}

func stripAuthParams(u *url.URL) {
	if u == nil || u.RawQuery == "" {
		return
	}
	q := u.Query()
	changed := false
	for k := range q {
		if _, ok := keepaliveAuthQueryKeys[strings.ToLower(k)]; ok {
			q.Del(k)
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
	}
}

func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(raw); err == nil {
		d := time.Until(at)
		if d <= 0 {
			return 0
		}
		return d
	}
	return 0
}

func parseEmbyTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || t.IsZero() || t.Year() < 1970 {
		return time.Time{}, false
	}
	return t, true
}

func (d *Emby) isEmbyOrigin(u *url.URL) bool {
	if u == nil {
		return false
	}
	serverURL, err := url.Parse(strings.TrimRight(strings.TrimSpace(d.URL), "/"))
	if err != nil {
		return false
	}
	return sameOrigin(serverURL, u)
}

func (d *Emby) classifyStreamHTTPStatus(resp *http.Response, action, target string, afterRead bool) error {
	if resp == nil {
		return fmt.Errorf("emby %s failed: target=%s", action, target)
	}
	if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) &&
		resp.Request != nil && resp.Request.URL != nil && !d.isEmbyOrigin(resp.Request.URL) {
		if afterRead {
			return fmt.Errorf("external %s returned status %d for %s", action, resp.StatusCode, target)
		}
		return fmt.Errorf("%w: external %s returned status %d for %s", ka.ErrMedia, action, resp.StatusCode, target)
	}
	return classifyHTTPStatus(resp.StatusCode, resp.Header.Get("Retry-After"), action, target)
}

func classifyHTTPStatus(status int, retryAfter string, action, target string) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: emby %s returned status %d for %s", ka.ErrAuth, action, status, target)
	case http.StatusTooManyRequests:
		return &ka.RetryAfterError{After: parseRetryAfter(retryAfter)}
	case http.StatusNotFound, http.StatusGone, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: emby %s returned status %d for %s", ka.ErrMedia, action, status, target)
	default:
		return fmt.Errorf("emby %s failed: target=%s status=%d", action, target, status)
	}
}

func classifyEmbyError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, ka.ErrAuth) || errors.Is(err, ka.ErrNoVideo) || errors.Is(err, ka.ErrMedia) || errors.Is(err, ka.ErrFFmpeg) {
		return err
	}
	var ra *ka.RetryAfterError
	if errors.As(err, &ra) {
		return err
	}
	var reqErr *embyHTTPError
	if errors.As(err, &reqErr) {
		switch reqErr.statusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("%w: %s", ka.ErrAuth, sanitizeErrorText(reqErr.Error()))
		case http.StatusTooManyRequests:
			return &ka.RetryAfterError{}
		case http.StatusNotFound, http.StatusGone, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
			return fmt.Errorf("%w: %s", ka.ErrMedia, sanitizeErrorText(reqErr.Error()))
		}
	}
	return errors.New(sanitizeErrorText(err.Error()))
}

var keepaliveSecret = regexp.MustCompile(`(?i)(api_key|x-emby-token|x-mediabrowser-token)=[^&[:space:]"')]*`)

func sanitizeErrorText(msg string) string {
	return keepaliveSecret.ReplaceAllString(msg, "$1=[redacted]")
}

func (d *Emby) sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var ra *ka.RetryAfterError
	if errors.As(err, &ra) {
		return err
	}
	if errors.Is(err, ka.ErrAuth) {
		return fmt.Errorf("%w: %s", ka.ErrAuth, sanitizeErrorText(err.Error()))
	}
	if errors.Is(err, ka.ErrMedia) {
		return fmt.Errorf("%w: %s", ka.ErrMedia, sanitizeErrorText(err.Error()))
	}
	if errors.Is(err, ka.ErrNoVideo) {
		return fmt.Errorf("%w: %s", ka.ErrNoVideo, sanitizeErrorText(err.Error()))
	}
	if errors.Is(err, ka.ErrFFmpeg) {
		return fmt.Errorf("%w: %s", ka.ErrFFmpeg, sanitizeErrorText(err.Error()))
	}
	return errors.New(sanitizeErrorText(err.Error()))
}

func redactURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "<invalid-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func (d *Emby) keepaliveGetJSON(ctx context.Context, endpoint string, query url.Values, out any, action string) error {
	token, userID := d.auth()
	if strings.TrimSpace(token) == "" || strings.TrimSpace(userID) == "" {
		return fmt.Errorf("%w: missing emby credentials", ka.ErrAuth)
	}
	err := d.doKeepaliveGetJSON(ctx, endpoint, query, token, out, action)
	if err == nil || !errors.Is(err, ka.ErrAuth) {
		return err
	}
	// If username+password are configured and the error was 401 (re-authable), try one relogin.
	var statusErr *keepaliveStatusError
	if !errors.As(err, &statusErr) || statusErr.code != http.StatusUnauthorized ||
		strings.TrimSpace(d.Username) == "" || strings.TrimSpace(d.Password) == "" {
		return err
	}
	if loginErr := d.relogin(ctx, token); loginErr != nil {
		return classifyEmbyError(loginErr)
	}
	newToken, _ := d.auth()
	return d.doKeepaliveGetJSON(ctx, endpoint, query, newToken, out, action)
}

type keepaliveStatusError struct {
	code int
	err  error
}

func (e *keepaliveStatusError) Error() string { return e.err.Error() }
func (e *keepaliveStatusError) Unwrap() error { return e.err }

func (d *Emby) doKeepaliveGetJSON(ctx context.Context, endpoint string, query url.Values, token string, out any, action string) error {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(d.URL), "/") + endpoint)
	if err != nil {
		return err
	}
	q := u.Query()
	for key, values := range query {
		q.Del(key)
		for _, value := range values {
			q.Add(key, value)
		}
	}
	q.Set("api_key", token)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Authorization", embyAuthorization(keepaliveDeviceID))
	req.Header.Set("User-Agent", embyUserAgent)

	resp, err := d.keepaliveHTTPClient(false).Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("emby %s failed: target=%s error=%q", action, endpoint, sanitizeErrorText(embyRequestCause(err).Error()))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.CopyN(io.Discard, resp.Body, keepaliveMaxErrorBytes)
		return &ka.RetryAfterError{After: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		_, _ = io.CopyN(io.Discard, resp.Body, keepaliveMaxErrorBytes)
		return &keepaliveStatusError{
			code: resp.StatusCode,
			err:  classifyHTTPStatus(resp.StatusCode, "", action, endpoint),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.CopyN(io.Discard, resp.Body, keepaliveMaxErrorBytes)
		return &keepaliveStatusError{
			code: resp.StatusCode,
			err:  classifyHTTPStatus(resp.StatusCode, resp.Header.Get("Retry-After"), action, endpoint),
		}
	}
	if out == nil {
		return nil
	}
	const maxJSON = 32 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSON+1))
	if len(body) > maxJSON {
		return fmt.Errorf("emby %s response too large", action)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("emby %s read failed: %w", action, err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("emby %s decode failed: %w", action, err)
	}
	return nil
}

func (d *Emby) keepaliveGetItemDetail(ctx context.Context, itemID, fields string) (*embyItem, error) {
	_, userID := d.auth()
	query := url.Values{}
	query.Set("Fields", fields)
	query.Set("EnableImages", "false")
	query.Set("EnableUserData", "true")
	var detail embyItem
	endpoint := "/Users/" + url.PathEscape(userID) + "/Items/" + url.PathEscape(itemID)
	if err := d.keepaliveGetJSON(ctx, endpoint, query, &detail, "keepalive item detail"); err != nil {
		return nil, err
	}
	return &detail, nil
}

func (d *Emby) newUpstreamMediaRequest(ctx context.Context, method, rawURL string, extraHeaders http.Header) (*http.Request, error) {
	target, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid media url", ka.ErrMedia)
	}
	scheme := strings.ToLower(target.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported media url scheme %q", ka.ErrMedia, target.Scheme)
	}

	serverURL, _ := url.Parse(strings.TrimRight(strings.TrimSpace(d.URL), "/"))
	isSame := sameOrigin(serverURL, target)

	stripAuthParams(target)
	if isSame {
		token, _ := d.auth()
		if token != "" {
			q := target.Query()
			q.Set("api_key", token)
			target.RawQuery = q.Encode()
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, target.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "identity")
	if isSame {
		req.Header.Set("User-Agent", embyUserAgent)
		req.Header.Set("X-Emby-Authorization", embyAuthorization(keepaliveDeviceID))
	}
	for _, key := range []string{"Range", "If-Range"} {
		if val := extraHeaders.Get(key); val != "" {
			req.Header.Set(key, val)
		}
	}
	return req, nil
}

// probeStreamSize discovers an unknown media size via a bounded HEAD request,
// falling back to a single-byte GET Range probe if needed.
func (d *Emby) probeStreamSize(ctx context.Context, itemID, mediaType string, source embyMediaSource) (int64, error) {
	streamURL, err := d.buildDirectStreamURL(itemID, mediaType, source)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ka.ErrMedia, err)
	}

	client := d.keepaliveHTTPClient(true)

	// 1. Try HEAD first with a shorter timeout; presigned cloud URLs and proxies
	// commonly reject HEAD (403/405/connection error) while serving GET Range.
	headCtx, headCancel := context.WithTimeout(ctx, keepaliveHeadTimeout)
	headReq, err := d.newUpstreamMediaRequest(headCtx, http.MethodHead, streamURL, nil)
	if err != nil {
		headCancel()
		return 0, err
	}
	resp, err := client.Do(headReq)
	if err != nil {
		headCancel()
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		// Fall through to GET bytes=0-0 probe when HEAD fails at the transport layer.
	} else {
		_, _ = io.CopyN(io.Discard, resp.Body, keepaliveMaxErrorBytes)
		_ = resp.Body.Close()
		headCancel()

		switch resp.StatusCode {
		case http.StatusOK:
			if resp.ContentLength > 0 {
				return resp.ContentLength, nil
			}
			if cl, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("Content-Length")), 10, 64); err == nil && cl > 0 {
				return cl, nil
			}
		case http.StatusTooManyRequests,
			http.StatusNotFound, http.StatusGone, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
			return 0, d.classifyStreamHTTPStatus(resp, "keepalive probe", itemID, false)
		default:
			// Fall through to GET bytes=0-0 on 401/403 (presigned GET URLs), 405/501/400, or 5xx.
		}
	}

	// 2. Fall back to bounded GET Range: bytes=0-0.
	rangeCtx, rangeCancel := context.WithTimeout(ctx, keepaliveProbeTimeout)
	defer rangeCancel()
	rangeReq, err := d.newUpstreamMediaRequest(rangeCtx, http.MethodGet, streamURL, http.Header{"Range": {"bytes=0-0"}})
	if err != nil {
		return 0, err
	}
	rangeResp, err := client.Do(rangeReq)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, fmt.Errorf("emby keepalive Range probe failed for %s: %s", redactURL(streamURL), sanitizeErrorText(embyRequestCause(err).Error()))
	}
	defer rangeResp.Body.Close()

	switch rangeResp.StatusCode {
	case http.StatusPartialContent:
		_, _ = io.CopyN(io.Discard, rangeResp.Body, 1)
		if total, ok := parseContentRangeTotal(rangeResp.Header.Get("Content-Range")); ok {
			return total, nil
		}
		return 0, nil
	case http.StatusOK:
		// Server ignored Range header; read headers only and abort immediately.
		if rangeResp.ContentLength > 0 {
			return rangeResp.ContentLength, nil
		}
		if cl, err := strconv.ParseInt(strings.TrimSpace(rangeResp.Header.Get("Content-Length")), 10, 64); err == nil && cl > 0 {
			return cl, nil
		}
		return 0, nil
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests,
		http.StatusNotFound, http.StatusGone, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		_, _ = io.CopyN(io.Discard, rangeResp.Body, keepaliveMaxErrorBytes)
		return 0, d.classifyStreamHTTPStatus(rangeResp, "keepalive range probe", itemID, false)
	default:
		_, _ = io.CopyN(io.Discard, rangeResp.Body, keepaliveMaxErrorBytes)
		if rangeResp.StatusCode >= 500 {
			return 0, classifyHTTPStatus(rangeResp.StatusCode, rangeResp.Header.Get("Retry-After"), "keepalive range probe", itemID)
		}
		return 0, nil
	}
}

func parseContentRangeTotal(header string) (int64, bool) {
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(strings.ToLower(header), "bytes ") {
		return 0, false
	}
	slash := strings.LastIndexByte(header, '/')
	if slash < 0 || slash+1 >= len(header) {
		return 0, false
	}
	totalStr := strings.TrimSpace(header[slash+1:])
	if totalStr == "*" || totalStr == "" {
		return 0, false
	}
	total, err := strconv.ParseInt(totalStr, 10, 64)
	if err != nil || total <= 0 {
		return 0, false
	}
	return total, true
}
