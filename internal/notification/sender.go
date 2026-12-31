package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultTelegramAPIBase = "https://api.telegram.org"
	defaultWebhookTemplate = `{"source":"{{source}}","event":"{{event}}","level":"{{level}}","title":"{{title}}","message":"{{message}}","storage_id":"{{storage_id}}"}`
	maxResponseBodyBytes   = 4096
)

var (
	sendTimeout     = 10 * time.Second
	telegramAPIBase = defaultTelegramAPIBase

	// httpClientOverride is set only by package tests to mock external endpoints.
	httpClientOverride *http.Client

	// lookupIPAddrFunc allows deterministic unit testing of DNS-based SSRF checks.
	lookupIPAddrFunc = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return net.DefaultResolver.LookupIPAddr(ctx, host)
	}

	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
	nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")
	thisNet     = netip.MustParsePrefix("0.0.0.0/8")

	forbiddenHeaders = map[string]struct{}{
		"host":              {},
		"content-length":    {},
		"transfer-encoding": {},
		"connection":        {},
		"keep-alive":        {},
		"proxy-connection":  {},
		"te":                {},
		"trailer":           {},
		"upgrade":           {},
	}

	defaultSafeClient = newSafeHTTPClient()
)

func newSafeHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 0,
	}
	transport := &http.Transport{
		Proxy: nil, // Bypass env proxies so dial-time IP checks cannot be circumvented.
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, errors.New("invalid destination address")
			}
			if isBlockedHostname(host) {
				return nil, errors.New("destination host is not allowed")
			}
			ips, err := resolveAndValidateHost(ctx, host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr == nil {
				lastErr = errors.New("failed to connect to destination")
			}
			return nil, lastErr
		},
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		DisableKeepAlives:     true,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return errors.New("redirects are not allowed")
		},
	}
}

func activeHTTPClient() *http.Client {
	if httpClientOverride != nil {
		return httpClientOverride
	}
	return defaultSafeClient
}

func isBlockedHostname(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") {
		return true
	}
	return false
}

func isUnsafeIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if !addr.IsValid() || !addr.IsGlobalUnicast() {
		return true
	}
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	if addr.Is4() {
		if cgnatPrefix.Contains(addr) || thisNet.Contains(addr) {
			return true
		}
	} else if addr.Is6() && nat64Prefix.Contains(addr) {
		b := addr.As16()
		embedded := net.IP(b[12:16])
		if isUnsafeIP(embedded) {
			return true
		}
	}
	return false
}

func resolveAndValidateHost(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		if isUnsafeIP(ip) {
			return nil, errors.New("destination IP is not allowed")
		}
		return []net.IP{ip}, nil
	}
	addrs, err := lookupIPAddrFunc(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, errors.New("failed to resolve destination host")
	}
	valid := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		if isUnsafeIP(a.IP) {
			return nil, errors.New("destination resolves to a disallowed IP")
		}
		valid = append(valid, a.IP)
	}
	return valid, nil
}

func validateWebhookURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return errors.New("invalid webhook URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return errors.New("webhook URL must use http or https")
	}
	if u.User != nil {
		return errors.New("webhook URL must not contain userinfo")
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("webhook URL host is required")
	}
	if isBlockedHostname(host) {
		return errors.New("webhook destination host is not allowed")
	}
	if ip := net.ParseIP(host); ip != nil && isUnsafeIP(ip) {
		return errors.New("webhook destination IP is not allowed")
	}
	return nil
}

func parseHeaders(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]string{}, nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return nil, errors.New("headers must be a valid JSON object of string values")
	}
	clean := make(map[string]string, len(m))
	for k, v := range m {
		key := strings.TrimSpace(k)
		if key == "" {
			return nil, errors.New("header name must not be empty")
		}
		if strings.ContainsAny(key, "\r\n:") || strings.ContainsAny(v, "\r\n") {
			return nil, errors.New("invalid control characters in headers")
		}
		if _, forbidden := forbiddenHeaders[strings.ToLower(key)]; forbidden {
			return nil, errors.New("forbidden header name")
		}
		clean[key] = v
	}
	return clean, nil
}

// jsonEscapeInner returns s JSON-string-escaped without the surrounding quotes,
// suitable for substitution inside JSON string literals in templates.
func jsonEscapeInner(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	out := strings.TrimSuffix(buf.String(), "\n")
	if len(out) >= 2 && out[0] == '"' && out[len(out)-1] == '"' {
		return out[1 : len(out)-1]
	}
	return out
}

func renderWebhookTemplate(tpl string, n Notification) ([]byte, error) {
	if strings.TrimSpace(tpl) == "" {
		tpl = defaultWebhookTemplate
	}
	replacer := strings.NewReplacer(
		"{{title}}", jsonEscapeInner(n.Title),
		"{{message}}", jsonEscapeInner(n.Message),
		"{{level}}", jsonEscapeInner(n.Level),
		"{{event}}", jsonEscapeInner(n.Event),
		"{{source}}", jsonEscapeInner(n.Source),
		"{{storage_id}}", jsonEscapeInner(strconv.FormatUint(uint64(n.StorageID), 10)),
	)
	rendered := []byte(replacer.Replace(tpl))
	if !json.Valid(rendered) {
		return nil, errors.New("rendered webhook template is not valid JSON")
	}
	return rendered, nil
}

func channelSecrets(ch *NotificationChannel) []string {
	if ch == nil {
		return nil
	}
	var secrets []string
	if ch.BotToken != "" {
		secrets = append(secrets, ch.BotToken, url.QueryEscape(ch.BotToken), url.PathEscape(ch.BotToken))
	}
	if ch.URL != "" {
		secrets = append(secrets, ch.URL)
	}
	if ch.Headers != "" {
		secrets = append(secrets, ch.Headers)
		if hdrs, err := parseHeaders(ch.Headers); err == nil {
			for _, v := range hdrs {
				if len(v) >= 4 {
					secrets = append(secrets, v)
				}
			}
		}
	}
	return secrets
}

func sanitizeError(err error, secrets ...string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, s := range secrets {
		if s == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, s, "[REDACTED]")
	}
	return truncateRunes(strings.TrimSpace(msg), maxErrorLen)
}

func sanitizeTransportError(err error, secrets ...string) string {
	if err == nil {
		return ""
	}
	var uerr *url.Error
	if errors.As(err, &uerr) && uerr.Err != nil {
		err = uerr.Err
	}
	return sanitizeError(err, secrets...)
}

func sendToChannel(ctx context.Context, ch *NotificationChannel, n *Notification) error {
	switch ch.Type {
	case ChannelTelegram:
		return sendTelegram(ctx, ch, n)
	case ChannelWebhook:
		return sendWebhook(ctx, ch, n)
	default:
		return errors.New("unsupported channel type")
	}
}

type telegramMessagePayload struct {
	ChatID                string `json:"chat_id"`
	MessageThreadID       int64  `json:"message_thread_id,omitempty"`
	Text                  string `json:"text"`
	DisableWebPagePreview bool   `json:"disable_web_page_preview"`
}

type telegramAPIResponse struct {
	OK          bool   `json:"ok"`
	ErrorCode   int    `json:"error_code"`
	Description string `json:"description"`
}

func sendTelegram(ctx context.Context, ch *NotificationChannel, n *Notification) error {
	if ch.BotToken == "" || ch.ChatID == "" {
		return errors.New("telegram channel is missing required fields")
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("[%s] %s", strings.ToUpper(n.Level), n.Title))
	if n.Message != "" {
		lines = append(lines, n.Message)
	}
	meta := fmt.Sprintf("source=%s event=%s", n.Source, n.Event)
	if n.StorageID > 0 {
		meta += fmt.Sprintf(" storage_id=%d", n.StorageID)
	}
	lines = append(lines, meta)

	payload := telegramMessagePayload{
		ChatID:                ch.ChatID,
		Text:                  strings.Join(lines, "\n"),
		DisableWebPagePreview: true,
	}
	if ch.TopicID != "" {
		tid, err := strconv.ParseInt(ch.TopicID, 10, 64)
		if err != nil || tid <= 0 {
			return errors.New("invalid telegram topic_id")
		}
		payload.MessageThreadID = tid
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return errors.New("failed to encode telegram payload")
	}

	endpoint := strings.TrimRight(telegramAPIBase, "/") + "/bot" + url.PathEscape(ch.BotToken) + "/sendMessage"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("failed to build telegram request")
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := activeHTTPClient().Do(req)
	if err != nil {
		return errors.New("telegram request failed: " + sanitizeTransportError(err, channelSecrets(ch)...))
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("telegram request failed: HTTP %d", resp.StatusCode)
	}
	var apiResp telegramAPIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return errors.New("telegram API returned invalid JSON")
	}
	if !apiResp.OK {
		if apiResp.ErrorCode > 0 {
			return fmt.Errorf("telegram API rejected message: code %d", apiResp.ErrorCode)
		}
		return errors.New("telegram API rejected message")
	}
	return nil
}

func sendWebhook(ctx context.Context, ch *NotificationChannel, n *Notification) error {
	if err := validateWebhookURL(ch.URL); err != nil {
		return err
	}
	headers, err := parseHeaders(ch.Headers)
	if err != nil {
		return err
	}
	body, err := renderWebhookTemplate(ch.Template, *n)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ch.URL, bytes.NewReader(body))
	if err != nil {
		return errors.New("failed to build webhook request")
	}
	hasContentType := false
	for k, v := range headers {
		if strings.EqualFold(k, "content-type") {
			hasContentType = true
		}
		req.Header.Set(k, v)
	}
	if !hasContentType {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := activeHTTPClient().Do(req)
	if err != nil {
		return errors.New("webhook request failed: " + sanitizeTransportError(err, channelSecrets(ch)...))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBodyBytes))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}
