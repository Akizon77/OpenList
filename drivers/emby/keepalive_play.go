package emby

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	ka "github.com/OpenListTeam/OpenList/v4/internal/keepalive"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	log "github.com/sirupsen/logrus"
)

const (
	keepaliveReportInterval = 10 * time.Second
	keepaliveStopTimeout    = 10 * time.Second
	keepaliveWaitDelay      = 3 * time.Second
	keepaliveFFmpegRWUs     = "30000000"
	keepaliveStderrLimit    = 4096
)

// KeepalivePlay negotiates a direct Emby playback session for v, relays the media
// through a private per-run loopback HTTP endpoint with Range support and byte
// metering, runs real FFmpeg (-re -progress -c copy -f null -), reports start
// only after the first successful media read, reports actual progress timestamps
// every 10s, always sends stop on exit after start, and verifies near-EOF completion.
func (d *Emby) KeepalivePlay(ctx context.Context, v ka.Video, offset int64, progress func(ticks, bytes int64)) (runErr error) {
	itemID := strings.TrimSpace(v.ID)
	sourceID := strings.TrimSpace(v.SourceID)
	if itemID == "" {
		return fmt.Errorf("%w: empty video id", ka.ErrMedia)
	}
	if offset < 0 {
		return fmt.Errorf("%w: negative playback offset %d", ka.ErrMedia, offset)
	}

	// Resolve FFmpeg binary from global settings before opening any Emby session.
	ffmpegPath := strings.TrimSpace(setting.GetStr(conf.TranscodeFFmpegPath, "ffmpeg"))
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	resolvedFFmpeg, err := exec.LookPath(ffmpegPath)
	if err != nil {
		return fmt.Errorf("%w: %v", ka.ErrFFmpeg, err)
	}

	// Re-check the item and source immediately before playback.
	detail, err := d.keepaliveGetItemDetail(ctx, itemID, keepalivePickFields)
	if err != nil {
		return err
	}
	if detail.IsFolder || !isKeepaliveItemType(detail.Type) {
		return fmt.Errorf("%w: item %s is no longer a playable movie or episode", ka.ErrMedia, itemID)
	}
	if mt := strings.TrimSpace(detail.MediaType); mt != "" && !strings.EqualFold(mt, "Video") {
		return fmt.Errorf("%w: item %s is not a video", ka.ErrMedia, itemID)
	}
	source := selectPlaybackSource(detail.MediaSources, sourceID)
	if source == nil || (sourceID != "" && !strings.EqualFold(strings.TrimSpace(source.ID), sourceID)) {
		return fmt.Errorf("%w: media source %q not found on item %s", ka.ErrMedia, sourceID, itemID)
	}
	totalTicks := source.RunTimeTicks
	if totalTicks <= 0 {
		totalTicks = detail.RunTimeTicks
	}
	if totalTicks <= 0 {
		totalTicks = v.Ticks
	}
	if totalTicks <= 0 {
		return fmt.Errorf("%w: item %s has unknown duration", ka.ErrMedia, itemID)
	}
	if offset >= totalTicks {
		return fmt.Errorf("%w: offset %d is at or beyond duration %d", ka.ErrMedia, offset, totalTicks)
	}

	// Negotiate direct playback session via existing Emby helper.
	info, err := d.buildPlaybackInfo(ctx, itemID, embyPlaybackInfoRequest{
		Mode:          "web",
		PlaybackMode:  "direct",
		DeviceID:      keepaliveDeviceID,
		MediaSourceID: source.ID,
	})
	if err != nil {
		return classifyEmbyError(err)
	}
	if info.PlaybackError != "" || strings.TrimSpace(info.PlaySessionID) == "" {
		return fmt.Errorf("emby keepalive playback negotiation failed for item %s", itemID)
	}
	if !strings.EqualFold(strings.TrimSpace(info.SelectedMediaSourceID), strings.TrimSpace(source.ID)) {
		return fmt.Errorf("%w: negotiated media source changed for item %s", ka.ErrMedia, itemID)
	}
	if !strings.EqualFold(info.PlaybackMethod, "DirectPlay") && !strings.EqualFold(info.PlaybackMethod, "DirectStream") {
		return fmt.Errorf("%w: expected direct playback, got %q", ka.ErrMedia, info.PlaybackMethod)
	}
	upstreamURL := strings.TrimSpace(info.PlaybackURL)
	if upstreamURL == "" {
		return fmt.Errorf("%w: empty playback url for item %s", ka.ErrMedia, itemID)
	}

	audioIdx := info.SelectedAudioStreamIndex
	subtitleIdx := info.SelectedSubtitleStreamIndex
	reportReq := func(pos int64) embyPlaybackReportRequest {
		return embyPlaybackReportRequest{
			DeviceID:            info.DeviceID,
			PlaySessionID:       info.PlaySessionID,
			MediaSourceID:       info.SelectedMediaSourceID,
			AudioStreamIndex:    &audioIdx,
			SubtitleStreamIndex: &subtitleIdx,
			PositionTicks:       pos,
			PlayMethod:          info.PlaybackMethod,
			VolumeLevel:         100,
		}
	}

	// Start private loopback relay before launching FFmpeg.
	ext := relayExtension(source.Container, upstreamURL)
	relay, err := d.startKeepaliveRelay(ctx, upstreamURL, ext, v.Limit)
	if err != nil {
		return err
	}

	currentTicks := offset
	started := false
	lastCallbackTicks := int64(-1)
	lastCallbackBytes := int64(-1)
	emitProgress := func(ticks int64, force bool) {
		bytesRead := relay.Bytes()
		if progress != nil && (force || ticks > lastCallbackTicks || bytesRead > lastCallbackBytes) {
			lastCallbackTicks = ticks
			lastCallbackBytes = bytesRead
			progress(ticks, bytesRead)
		}
	}

	// Always emit final progress (including final metered bytes on failure) on
	// the caller's goroutine, and always send stop if start was sent.
	defer func() {
		relay.Close()
		emitProgress(currentTicks, true)
		if !started {
			return
		}
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), keepaliveStopTimeout)
		defer cancel()
		stopErr := d.reportPlayback(stopCtx, embyPlaybackStopMethod, itemID, reportReq(currentTicks))
		if stopErr != nil {
			classified := classifyEmbyError(stopErr)
			if runErr == nil {
				runErr = classified
			} else {
				log.WithError(d.sanitizeError(classified)).Warnf("emby keepalive stop report failed for item %s", itemID)
			}
		}
	}()

	// Run real FFmpeg against the private loopback relay URL (no secrets in args).
	// Restrict protocol_whitelist and format_whitelist so malicious media cannot
	// trigger nested non-loopback fetches (e.g. HLS/DASH/concat/external drefs).
	args := buildKeepaliveFFmpegArgs(relay.URL, ext, offset)
	cmd := exec.CommandContext(relay.ctx, resolvedFFmpeg, args...)
	cmd.WaitDelay = keepaliveWaitDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		runErr = err
		return runErr
	}
	stderrBuf := &limitedBuffer{limit: keepaliveStderrLimit}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			runErr = fmt.Errorf("%w: %v", ka.ErrFFmpeg, err)
		} else {
			runErr = err
		}
		return runErr
	}

	// Forward FFmpeg -progress lines to the main goroutine so reportPlayback
	// and progress callbacks execute strictly on the caller's goroutine.
	linesCh := make(chan string, 32)
	scanErrCh := make(chan error, 1)
	go func() {
		defer close(linesCh)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			linesCh <- strings.TrimSpace(scanner.Text())
		}
		scanErrCh <- scanner.Err()
	}()

	lastReportAt := time.Now()
	lastReportedTicks := offset
	sawFFmpegTick := false
	sawProgressEnd := false
	var pendingOutTimeUS int64
	hasPendingOutTime := false
	var firstReadCh <-chan struct{} = relay.firstReadCh

	ensureStarted := func() error {
		if started || !relay.HasRead() {
			return nil
		}
		// A relay failure can kill FFmpeg while Emby is accepting the start.
		// Let this bounded request finish so its successful start is paired with a stop.
		if e := relay.Err(); e != nil {
			return e
		}
		startCtx, cancel := context.WithTimeout(ctx, keepaliveStopTimeout)
		defer cancel()
		if sErr := d.reportPlayback(startCtx, embyPlaybackStartMethod, itemID, reportReq(offset)); sErr != nil {
			classified := classifyEmbyError(sErr)
			relay.recordError(classified)
			return classified
		}
		started = true
		lastReportAt = time.Now()
		lastReportedTicks = offset
		return nil
	}

loop:
	for linesCh != nil {
		select {
		case <-firstReadCh:
			firstReadCh = nil
			if sErr := ensureStarted(); sErr != nil {
				runErr = sErr
				break loop
			}
		case line, ok := <-linesCh:
			if !ok {
				linesCh = nil
				break
			}
			key, val, hasKV := strings.Cut(line, "=")
			if !hasKV {
				continue
			}
			switch key {
			case "out_time_us":
				if us, parseErr := strconv.ParseInt(strings.TrimSpace(val), 10, 64); parseErr == nil && us >= 0 {
					pendingOutTimeUS = us
					hasPendingOutTime = true
				}
			case "out_time_ms":
				// Prefer out_time_us; older ffmpeg builds emit microseconds under out_time_ms.
				if !hasPendingOutTime {
					if us, parseErr := strconv.ParseInt(strings.TrimSpace(val), 10, 64); parseErr == nil && us >= 0 {
						pendingOutTimeUS = us
						hasPendingOutTime = true
					}
				}
			case "progress":
				if hasPendingOutTime {
					pos := offset + pendingOutTimeUS*10
					if totalTicks > 0 && pos > totalTicks {
						pos = totalTicks
					}
					if pos > currentTicks {
						currentTicks = pos
					}
					sawFFmpegTick = true
					hasPendingOutTime = false
				}
				if val == "end" {
					sawProgressEnd = true
				}
				if sErr := ensureStarted(); sErr != nil {
					runErr = sErr
					break loop
				}
				emitProgress(currentTicks, val == "end")

				// Only report progress to Emby every 10s when position actually advanced.
				if started && time.Since(lastReportAt) >= keepaliveReportInterval && currentTicks > lastReportedTicks {
					if rErr := d.reportPlayback(relay.ctx, embyPlaybackProgressMethod, itemID, reportReq(currentTicks)); rErr != nil {
						classified := classifyEmbyError(rErr)
						relay.recordError(classified)
						runErr = classified
						break loop
					}
					lastReportedTicks = currentTicks
					lastReportAt = time.Now()
				}
			}
		}
	}

	waitErr := cmd.Wait()
	// Drain any remaining scanner error without blocking if we broke out early.
	var scanErr error
	if linesCh != nil {
		relay.cancel()
		for range linesCh {
		}
	}
	scanErr = <-scanErrCh
	relay.Close()

	if ctx.Err() != nil {
		runErr = ctx.Err()
		return runErr
	}
	// Preserve the originating relay error, not a consequent cancellation.
	if relayErr := relay.Err(); relayErr != nil {
		return relayErr
	}
	if runErr != nil {
		return runErr
	}
	if waitErr != nil {
		detailMsg := sanitizeFFmpegStderr(stderrBuf.String(), relay.URL)
		if detailMsg != "" {
			runErr = fmt.Errorf("%w: ffmpeg exited with %v: %s", ka.ErrMedia, waitErr, detailMsg)
		} else {
			runErr = fmt.Errorf("%w: ffmpeg exited with %v", ka.ErrMedia, waitErr)
		}
		return runErr
	}
	if scanErr != nil {
		runErr = fmt.Errorf("read ffmpeg progress: %w", scanErr)
		return runErr
	}
	if !relay.HasRead() || !sawFFmpegTick || !sawProgressEnd || !isNearEOF(currentTicks, totalTicks) {
		runErr = fmt.Errorf("%w: playback ended before EOF (position=%d duration=%d)", ka.ErrMedia, currentTicks, totalTicks)
		return runErr
	}
	// If FFmpeg finished before our select observed firstReadCh, report start before deferred stop.
	if sErr := ensureStarted(); sErr != nil {
		runErr = sErr
		return runErr
	}
	return runErr
}

func keepaliveFormatWhitelist(ext string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case "mp4", "m4v", "mov", "m4a", "3gp", "3g2", "mj2":
		return "mov,mp4,m4a,3gp,3g2,mj2", true
	case "mkv", "matroska", "webm":
		return "matroska,webm", false
	case "ts", "mpegts", "m2ts", "mts":
		return "mpegts", false
	case "flv":
		return "flv", false
	case "avi":
		return "avi", false
	case "ogg", "ogv":
		return "ogg", false
	default:
		return "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm,mpegts,flv,avi,ogg", false
	}
}

func buildKeepaliveFFmpegArgs(relayURL, ext string, offset int64) []string {
	whitelist, isMov := keepaliveFormatWhitelist(ext)
	args := []string{
		"-hide_banner",
		"-nostdin",
		"-loglevel", "error",
		"-re",
		"-progress", "pipe:1",
		"-stats_period", "1",
		"-protocol_whitelist", "http,tcp",
		"-format_whitelist", whitelist,
	}
	if isMov {
		args = append(args, "-enable_drefs", "0")
	}
	if offset > 0 {
		seconds := float64(offset) / float64(ticksPerSecond)
		args = append(args, "-ss", strconv.FormatFloat(seconds, 'f', 3, 64))
	}
	args = append(args,
		"-rw_timeout", keepaliveFFmpegRWUs,
		"-i", relayURL,
		"-c", "copy",
		"-f", "null",
		"-",
	)
	return args
}

func isNearEOF(currentTicks, totalTicks int64) bool {
	if currentTicks <= 0 || totalTicks <= 0 {
		return false
	}
	// Align with Emby's default 90% played threshold so .strm items whose
	// TMDB/NFO RunTimeTicks are rounded to whole minutes are not rejected
	// after FFmpeg reads cleanly to EOF.
	tolerance := totalTicks / 10
	if totalTicks > ticksPerSecond && tolerance < ticksPerSecond/2 {
		tolerance = ticksPerSecond / 2
	}
	return currentTicks >= totalTicks-tolerance
}

func relayExtension(container, rawURL string) string {
	ext := strings.TrimSpace(strings.SplitN(container, ",", 2)[0])
	ext = strings.TrimPrefix(strings.ToLower(ext), ".")
	if ext == "" {
		if u, err := url.Parse(rawURL); err == nil {
			ext = strings.TrimPrefix(strings.ToLower(path.Ext(u.Path)), ".")
		}
	}
	var b strings.Builder
	for _, r := range ext {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "mp4"
	}
	return b.String()
}

func sanitizeFFmpegStderr(raw, relayURL string) string {
	msg := strings.TrimSpace(raw)
	if relayURL != "" {
		msg = strings.ReplaceAll(msg, relayURL, "<relay>")
	}
	return sanitizeErrorText(msg)
}

type limitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return len(p), nil
	}
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type keepaliveRelay struct {
	URL          string
	token        string
	expectedPath string
	upstreamURL  string
	limit        int64
	driver       *Emby
	client       *http.Client

	ctx       context.Context
	cancel    context.CancelFunc
	server    *http.Server
	wg        sync.WaitGroup
	bytesRead atomic.Int64
	readMu    sync.Mutex

	hasRead     atomic.Bool
	firstRead   sync.Once
	firstReadCh chan struct{}

	errMu     sync.Mutex
	fatalErr  error
	closeOnce sync.Once
}

func (d *Emby) startKeepaliveRelay(parent context.Context, upstreamURL, ext string, limit int64) (*keepaliveRelay, error) {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, fmt.Errorf("generate keepalive relay token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen keepalive relay: %w", err)
	}

	ctx, cancel := context.WithCancel(parent)
	expectedPath := "/" + token + "/media." + ext
	relay := &keepaliveRelay{
		URL:          "http://" + ln.Addr().String() + expectedPath,
		token:        token,
		expectedPath: expectedPath,
		upstreamURL:  upstreamURL,
		limit:        limit,
		driver:       d,
		client:       d.keepaliveHTTPClient(true),
		ctx:          ctx,
		cancel:       cancel,
		firstReadCh:  make(chan struct{}),
	}
	relay.server = &http.Server{
		Handler:           http.HandlerFunc(relay.serveHTTP),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	relay.wg.Add(1)
	go func() {
		defer relay.wg.Done()
		_ = relay.server.Serve(ln)
	}()
	return relay, nil
}

func (r *keepaliveRelay) Close() {
	r.closeOnce.Do(func() {
		r.cancel()
		_ = r.server.Close()
		r.wg.Wait()
	})
}

func (r *keepaliveRelay) Bytes() int64 {
	return r.bytesRead.Load()
}

func (r *keepaliveRelay) HasRead() bool {
	return r.hasRead.Load()
}

func (r *keepaliveRelay) markRead() {
	r.firstRead.Do(func() {
		r.hasRead.Store(true)
		close(r.firstReadCh)
	})
}

func (r *keepaliveRelay) recordError(err error) {
	if err == nil {
		return
	}
	r.errMu.Lock()
	if r.fatalErr == nil {
		r.fatalErr = err
		r.errMu.Unlock()
		r.cancel()
		return
	}
	r.errMu.Unlock()
}

func (r *keepaliveRelay) Err() error {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	return r.fatalErr
}

func (r *keepaliveRelay) serveHTTP(w http.ResponseWriter, req *http.Request) {
	r.wg.Add(1)
	defer r.wg.Done()
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.URL.Path), []byte(r.expectedPath)) != 1 {
		http.NotFound(w, req)
		return
	}

	upstreamReq, err := r.driver.newUpstreamMediaRequest(req.Context(), req.Method, r.upstreamURL, req.Header)
	if err != nil {
		r.recordError(err)
		http.Error(w, "bad upstream request", http.StatusBadGateway)
		return
	}

	resp, err := r.client.Do(upstreamReq)
	if err != nil {
		if r.ctx.Err() != nil || req.Context().Err() != nil {
			return
		}
		r.recordError(errors.New("media request interrupted"))
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests,
		http.StatusNotFound, http.StatusGone, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		_, _ = io.CopyN(io.Discard, resp.Body, keepaliveMaxErrorBytes)
		r.recordError(r.driver.classifyStreamHTTPStatus(resp, "keepalive stream", redactURL(r.upstreamURL), r.HasRead()))
		w.WriteHeader(resp.StatusCode)
		return
	case http.StatusRequestedRangeNotSatisfiable:
		// FFmpeg probes EOF with Range requests on seekable MP4; pass 416 through without failing.
		copySafeMediaHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		return
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		_, _ = io.CopyN(io.Discard, resp.Body, keepaliveMaxErrorBytes)
		if resp.StatusCode >= 500 {
			r.recordError(classifyHTTPStatus(resp.StatusCode, resp.Header.Get("Retry-After"), "keepalive stream", redactURL(r.upstreamURL)))
		}
		w.WriteHeader(resp.StatusCode)
		return
	}

	copySafeMediaHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if req.Method == http.MethodHead {
		return
	}

	buf := make([]byte, 32*1024)
	for {
		// Concurrent Range requests share one transfer budget.
		r.readMu.Lock()
		maxRead := int64(len(buf))
		if r.limit > 0 {
			maxRead = min(maxRead, r.limit-r.Bytes())
		}
		if maxRead <= 0 {
			r.readMu.Unlock()
			r.recordError(fmt.Errorf("%w: keepalive stream reached limit of %d bytes", ka.ErrMedia, r.limit))
			return
		}
		n, readErr := resp.Body.Read(buf[:maxRead])
		r.bytesRead.Add(int64(n))
		r.readMu.Unlock()
		if n > 0 {
			r.markRead()
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				// Client (FFmpeg) routinely closes probe connections early when reading MP4 atoms.
				return
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && req.Context().Err() == nil && r.ctx.Err() == nil {
				r.recordError(errors.New("media read interrupted"))
			}
			return
		}
	}
}

func copySafeMediaHeaders(dst, src http.Header) {
	for _, key := range []string{
		"Content-Type",
		"Content-Length",
		"Content-Range",
		"Accept-Ranges",
		"ETag",
		"Last-Modified",
	} {
		if val := src.Get(key); val != "" {
			dst.Set(key, val)
		}
	}
}
