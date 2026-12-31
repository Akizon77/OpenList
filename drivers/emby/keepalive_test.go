package emby

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	ka "github.com/OpenListTeam/OpenList/v4/internal/keepalive"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

func setTestFFmpegPath(t *testing.T, path string) {
	t.Helper()
	op.Cache.SetSetting(conf.TranscodeFFmpegPath, &model.SettingItem{Key: conf.TranscodeFFmpegPath, Value: path})
	t.Cleanup(func() {
		op.Cache.ClearAll()
	})
}

func generateTestMP4(t *testing.T, durationSec int, faststart bool) ([]byte, int64) {
	t.Helper()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	outPath := filepath.Join(dir, "sample.mp4")
	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc=size=160x120:rate=10:duration=%d", durationSec),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", durationSec),
		"-c:v", "libx264", "-g", "10", "-keyint_min", "10", "-sc_threshold", "0",
		"-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "32k",
	}
	if faststart {
		args = append(args, "-movflags", "+faststart")
	}
	args = append(args, outPath)
	cmd := exec.Command(ffmpegPath, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate test mp4 failed: %v\n%s", err, out)
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read test mp4: %v", err)
	}
	return data, int64(durationSec) * ticksPerSecond
}

func TestKeepaliveAccount(t *testing.T) {
	d := &Emby{
		Addition: Addition{
			URL:    "https://user:secret@Emby.Example.COM/emby/?api_key=leak#frag",
			ApiKey: "super-secret-api-key",
		},
	}
	d.setAuth("live-token", "user-42")
	got := d.KeepaliveAccount()
	if got != "https://emby.example.com/emby|user-42" {
		t.Fatalf("KeepaliveAccount() = %q", got)
	}
	for _, secret := range []string{"secret", "leak", "super-secret", "live-token", "api_key", "frag"} {
		if strings.Contains(got, secret) {
			t.Errorf("account key leaked %q: %q", secret, got)
		}
	}

	d.setAuth("live-token", "")
	if got := d.KeepaliveAccount(); got != "" {
		t.Fatalf("expected empty account key without userID, got %q", got)
	}
}

func TestKeepaliveHistory(t *testing.T) {
	t2 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	var seenQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Users/test-user/Items" {
			http.NotFound(w, r)
			return
		}
		seenQuery = r.URL.RawQuery
		q := r.URL.Query()
		if q.Get("ParentId") != "root-1" {
			t.Errorf("ParentId = %q, want root-1", q.Get("ParentId"))
		}
		if q.Get("IsPlayed") != "true" {
			t.Errorf("IsPlayed = %q, want true", q.Get("IsPlayed"))
		}
		if q.Get("SortBy") != "DatePlayed" || q.Get("SortOrder") != "Descending" {
			t.Errorf("sort = %q %q", q.Get("SortBy"), q.Get("SortOrder"))
		}
		resp := listResp{
			TotalRecordCount: ptrInt(4),
			Items: []embyItem{
				// In-progress item with newer date must be skipped.
				{ID: "inprog", Type: "Movie", UserData: embyUserData{Played: true, PlaybackPositionTicks: 500, LastPlayedDate: t2.Add(time.Hour).Format(time.RFC3339Nano)}},
				// Missing date must be skipped.
				{ID: "nodate", Type: "Episode", UserData: embyUserData{Played: true}},
				// Non movie/episode must be skipped.
				{ID: "audio", Type: "Audio", UserData: embyUserData{Played: true, LastPlayedDate: t2.Add(2 * time.Hour).Format(time.RFC3339Nano)}},
				// Valid completed movie.
				{ID: "ok1", Type: "Movie", UserData: embyUserData{Played: true, LastPlayedDate: t2.Format(time.RFC3339Nano)}},
				{ID: "ok2", Type: "Episode", UserData: embyUserData{Played: true, LastPlayedDate: t1.Format(time.RFC3339Nano)}},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	d := newTestEmby(srv)
	d.RootFolderID = "root-1"
	got, err := d.KeepaliveHistory(context.Background())
	if err != nil {
		t.Fatalf("KeepaliveHistory failed: %v", err)
	}
	if !got.Equal(t2) {
		t.Fatalf("got %v, want %v (query=%s)", got, t2, seenQuery)
	}
}

func TestKeepaliveHistoryErrors(t *testing.T) {
	t.Run("auth 401", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()
		d := newTestEmby(srv)
		_, err := d.KeepaliveHistory(context.Background())
		if !errors.Is(err, ka.ErrAuth) {
			t.Fatalf("expected ErrAuth, got %v", err)
		}
	})

	t.Run("rate limit 429 retry-after", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "42")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()
		d := newTestEmby(srv)
		_, err := d.KeepaliveHistory(context.Background())
		var ra *ka.RetryAfterError
		if !errors.As(err, &ra) || ra.After != 42*time.Second {
			t.Fatalf("expected RetryAfterError(42s), got %T %v", err, err)
		}
	})
}

func TestKeepalivePickFilteringProbingAndFallback(t *testing.T) {
	const tenMin = 10 * 60 * ticksPerSecond
	const twentyMB = int64(20 * 1024 * 1024)
	const probeSize = int64(12 * 1024 * 1024)
	playedAt := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)

	items := map[string]embyItem{
		"inprog": {
			ID: "inprog", Name: "InProgress", Type: "Movie", MediaType: "Video", RunTimeTicks: tenMin,
			UserData:     embyUserData{Played: true, PlaybackPositionTicks: 1000},
			MediaSources: []embyMediaSource{{ID: "s1", Size: twentyMB, RunTimeTicks: tenMin, SupportsDirectPlay: true}},
		},
		"unknown-dur": {
			ID: "unknown-dur", Name: "UnknownDur", Type: "Movie", MediaType: "Video",
			MediaSources: []embyMediaSource{{ID: "s1", Size: twentyMB, SupportsDirectPlay: true}},
		},
		"multi-nosize": {
			// Two sources without Source.Size must NOT use item.Size; must HEAD/Range probe.
			ID: "multi-nosize", Name: "MultiNoSize", Type: "Movie", MediaType: "Video", Size: 999 * 1024 * 1024, RunTimeTicks: tenMin,
			UserData: embyUserData{Played: true, LastPlayedDate: playedAt, PlayCount: 2},
			MediaSources: []embyMediaSource{
				{ID: "ms-a", Container: "mp4", RunTimeTicks: tenMin, SupportsDirectPlay: true},
				{ID: "ms-b", Container: "mkv", RunTimeTicks: tenMin, SupportsDirectPlay: true},
			},
		},
		"unique-item-size": {
			ID: "unique-item-size", Name: "UniqueItemSize", Type: "Episode", MediaType: "Video", Size: twentyMB, RunTimeTicks: tenMin,
			UserData:     embyUserData{Played: true, LastPlayedDate: playedAt, PlayCount: 1},
			MediaSources: []embyMediaSource{{ID: "ms-u", Container: "mp4", RunTimeTicks: tenMin, SupportsDirectPlay: true}},
		},
	}

	var headHits, rangeHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users/test-user/Items":
			list := make([]embyItem, 0, len(items))
			for _, it := range items {
				list = append(list, it)
			}
			_ = json.NewEncoder(w).Encode(listResp{TotalRecordCount: ptrInt(len(list)), Items: list})
		case strings.HasPrefix(r.URL.Path, "/Users/test-user/Items/"):
			id := strings.TrimPrefix(r.URL.Path, "/Users/test-user/Items/")
			it, ok := items[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(it)
		case r.URL.Path == "/Videos/multi-nosize/stream.mp4" || r.URL.Path == "/Videos/multi-nosize/stream.mkv":
			if r.Method == http.MethodHead {
				headHits.Add(1)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if r.Header.Get("Range") == "bytes=0-0" {
				rangeHits.Add(1)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", probeSize))
				w.Header().Set("Content-Length", "1")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte{0})
				return
			}
			w.WriteHeader(http.StatusBadRequest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := newTestEmby(srv)
	cfg := ka.Config{MinMinutes: 5, MaxMinutes: 25, MaxMB: 50, PreferPlayed: true}

	// Test unique item size picked and Limit set from MaxMB.
	v, err := d.KeepalivePick(context.Background(), cfg, []string{"multi-nosize"})
	if err != nil {
		t.Fatalf("KeepalivePick unique failed: %v", err)
	}
	if v.ID != "unique-item-size" || v.Size != twentyMB || v.Limit != int64(50*1024*1024) {
		t.Fatalf("unexpected video: %+v", v)
	}

	// Test multi-version item probes HEAD -> Range bytes=0-0 instead of blindly using item.Size (999MB).
	v2, err := d.KeepalivePick(context.Background(), cfg, []string{"unique-item-size"})
	if err != nil {
		t.Fatalf("KeepalivePick probe failed: %v", err)
	}
	if v2.ID != "multi-nosize" || v2.Size != probeSize {
		t.Fatalf("unexpected probed video: %+v", v2)
	}
	if headHits.Load() == 0 || rangeHits.Load() == 0 {
		t.Fatalf("expected HEAD and Range probes, got head=%d range=%d", headHits.Load(), rangeHits.Load())
	}

	// Test recent items are used as fallback when NO other eligible video matches.
	v3, err := d.KeepalivePick(context.Background(), cfg, []string{"unique-item-size", "multi-nosize"})
	if err != nil {
		t.Fatalf("KeepalivePick recent fallback failed: %v", err)
	}
	if v3.ID != "unique-item-size" && v3.ID != "multi-nosize" {
		t.Fatalf("unexpected fallback video: %+v", v3)
	}
}

func TestKeepalivePickFolderVerification(t *testing.T) {
	nodes := map[string]embyItem{
		"root":    {ID: "root", IsFolder: true},
		"child":   {ID: "child", IsFolder: true, ParentID: "root"},
		"grand":   {ID: "grand", IsFolder: true, ParentID: "child"},
		"outside": {ID: "outside", IsFolder: true, ParentID: "other-root"},
	}
	const tenMin = 10 * 60 * ticksPerSecond
	vid := embyItem{
		ID: "v1", Name: "Vid", Type: "Movie", MediaType: "Video", RunTimeTicks: tenMin,
		UserData:     embyUserData{Played: true},
		MediaSources: []embyMediaSource{{ID: "s1", Size: 10 << 20, RunTimeTicks: tenMin, SupportsDirectPlay: true}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users/test-user/Items":
			_ = json.NewEncoder(w).Encode(listResp{TotalRecordCount: ptrInt(1), Items: []embyItem{vid}})
		case r.URL.Path == "/Items/grand/Ancestors":
			// Force ParentId fallback by returning 404.
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/Items/outside/Ancestors":
			_ = json.NewEncoder(w).Encode([]embyItem{{ID: "other-root", IsFolder: true}})
		case strings.HasPrefix(r.URL.Path, "/Users/test-user/Items/"):
			id := strings.TrimPrefix(r.URL.Path, "/Users/test-user/Items/")
			if id == "v1" {
				_ = json.NewEncoder(w).Encode(vid)
				return
			}
			it, ok := nodes[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(it)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := newTestEmby(srv)
	d.RootFolderID = "root"
	cfg := ka.Config{FolderID: "grand", MinMinutes: 5, MaxMinutes: 25, MaxMB: 50}
	if _, err := d.KeepalivePick(context.Background(), cfg, nil); err != nil {
		t.Fatalf("expected grand folder under root to succeed, got %v", err)
	}

	cfg.FolderID = "outside"
	if _, err := d.KeepalivePick(context.Background(), cfg, nil); !errors.Is(err, ka.ErrNoVideo) {
		t.Fatalf("expected ErrNoVideo for outside folder, got %v", err)
	}
}

func TestKeepaliveVerify(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var current embyUserData
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(embyItem{ID: "v1", Type: "Movie", UserData: current})
	}))
	defer srv.Close()
	d := newTestEmby(srv)
	baseline := ka.Video{ID: "v1", LastPlayed: base, PlayCount: 2}

	for _, tc := range []struct {
		name string
		data embyUserData
		want bool
	}{
		{"stale same date and count", embyUserData{Played: true, LastPlayedDate: base.Format(time.RFC3339Nano), PlayCount: 2}, false},
		{"unplayed even newer date", embyUserData{Played: false, LastPlayedDate: base.Add(time.Hour).Format(time.RFC3339Nano), PlayCount: 3}, false},
		{"played newer date", embyUserData{Played: true, LastPlayedDate: base.Add(time.Minute).Format(time.RFC3339Nano), PlayCount: 2}, true},
		{"played increased count", embyUserData{Played: true, LastPlayedDate: base.Format(time.RFC3339Nano), PlayCount: 3}, true},
		{"older date same count", embyUserData{Played: true, LastPlayedDate: base.Add(-time.Hour).Format(time.RFC3339Nano), PlayCount: 2}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current = tc.data
			got, err := d.KeepaliveVerify(context.Background(), baseline)
			if err != nil {
				t.Fatalf("KeepaliveVerify error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestKeepalivePlayRealFFmpegSeekableAndResume(t *testing.T) {
	setTestFFmpegPath(t, "ffmpeg")
	mp4Data, totalTicks := generateTestMP4(t, 3, false) // non-faststart MP4 exercises Range seeking!

	var mu sync.Mutex
	var events []string
	var startPos, stopPos int64
	var sawRange bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/test-user/Items/vid1":
			_ = json.NewEncoder(w).Encode(embyItem{
				ID: "vid1", Name: "TestClip", Type: "Movie", MediaType: "Video", RunTimeTicks: totalTicks,
				MediaSources: []embyMediaSource{{
					ID: "src1", Container: "mp4", Size: int64(len(mp4Data)), RunTimeTicks: totalTicks,
					SupportsDirectPlay: true, SupportsDirectStream: true,
				}},
			})
		case "/Items/vid1/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(embyPlaybackInfoResp{
				PlaySessionID: "sess-123",
				MediaSources: []embyMediaSource{{
					ID: "src1", Container: "mp4", Size: int64(len(mp4Data)), RunTimeTicks: totalTicks,
					SupportsDirectPlay: true, SupportsDirectStream: true,
				}},
			})
		case "/Sessions/Playing":
			var rep embyPlaybackReport
			_ = json.NewDecoder(r.Body).Decode(&rep)
			mu.Lock()
			events = append(events, "start")
			startPos = rep.PositionTicks
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/Sessions/Playing/Progress":
			mu.Lock()
			events = append(events, "progress")
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/Sessions/Playing/Stopped":
			var rep embyPlaybackReport
			_ = json.NewDecoder(r.Body).Decode(&rep)
			mu.Lock()
			events = append(events, "stop")
			stopPos = rep.PositionTicks
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/Videos/vid1/stream.mp4":
			if r.Header.Get("Range") != "" {
				mu.Lock()
				sawRange = true
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "stream.mp4", time.Time{}, bytes.NewReader(mp4Data))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := newTestEmby(srv)
	video := ka.Video{ID: "vid1", Name: "TestClip", SourceID: "src1", Size: int64(len(mp4Data)), Ticks: totalTicks}

	t.Run("full playback non-faststart mp4", func(t *testing.T) {
		mu.Lock()
		events, startPos, stopPos, sawRange = nil, 0, 0, false
		mu.Unlock()

		var lastTicks, lastBytes int64
		var cbCount int
		if err := d.KeepalivePlay(context.Background(), video, 0, func(ticks, bytes int64) {
			cbCount++
			if ticks < lastTicks || bytes < lastBytes {
				t.Errorf("progress went backwards: (%d,%d) after (%d,%d)", ticks, bytes, lastTicks, lastBytes)
			}
			lastTicks, lastBytes = ticks, bytes
		}); err != nil {
			t.Fatalf("KeepalivePlay failed: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(events) < 2 || events[0] != "start" || events[len(events)-1] != "stop" {
			t.Fatalf("unexpected events: %v", events)
		}
		if startPos != 0 || !isNearEOF(stopPos, totalTicks) {
			t.Fatalf("unexpected start/stop positions: start=%d stop=%d total=%d", startPos, stopPos, totalTicks)
		}
		if !sawRange {
			t.Errorf("expected Range request for non-faststart MP4")
		}
		if cbCount == 0 || lastBytes <= 0 || !isNearEOF(lastTicks, totalTicks) {
			t.Fatalf("unexpected progress callbacks: count=%d ticks=%d bytes=%d", cbCount, lastTicks, lastBytes)
		}
	})

	t.Run("offset resume", func(t *testing.T) {
		mu.Lock()
		events, startPos, stopPos, sawRange = nil, 0, 0, false
		mu.Unlock()

		offset := ticksPerSecond // 1s into 3s clip
		var lastTicks, lastBytes int64
		if err := d.KeepalivePlay(context.Background(), video, offset, func(ticks, bytes int64) {
			lastTicks, lastBytes = ticks, bytes
		}); err != nil {
			t.Fatalf("KeepalivePlay resume failed: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(events) < 2 || events[0] != "start" || events[len(events)-1] != "stop" {
			t.Fatalf("unexpected resume events: %v", events)
		}
		if startPos != offset || !isNearEOF(stopPos, totalTicks) {
			t.Fatalf("unexpected resume positions: start=%d stop=%d total=%d", startPos, stopPos, totalTicks)
		}
		if lastBytes <= 0 || !isNearEOF(lastTicks, totalTicks) {
			t.Fatalf("unexpected resume callback: ticks=%d bytes=%d", lastTicks, lastBytes)
		}
	})
}

func TestKeepalivePlayGuardsAndFailures(t *testing.T) {
	setTestFFmpegPath(t, "ffmpeg")
	mp4Data, totalTicks := generateTestMP4(t, 3, true)

	t.Run("byte limit exceeded returns ErrMedia and reports final bytes", func(t *testing.T) {
		var started, stopped atomic.Bool
		srv := newKeepaliveMockPlayServer(t, "vid1", "src1", totalTicks, mp4Data, func(event string, _ embyPlaybackReport) {
			if event == "start" {
				started.Store(true)
			}
			if event == "stop" {
				stopped.Store(true)
			}
		})
		defer srv.Close()
		d := newTestEmby(srv)
		var finalBytes int64
		err := d.KeepalivePlay(context.Background(), ka.Video{
			ID: "vid1", SourceID: "src1", Ticks: totalTicks, Limit: 2048,
		}, 0, func(_, b int64) {
			finalBytes = b
		})
		if !errors.Is(err, ka.ErrMedia) {
			t.Fatalf("expected ErrMedia on byte limit exceeded, got %v", err)
		}
		if finalBytes != 2048 {
			t.Fatalf("expected final metered bytes equal to limit, got %d", finalBytes)
		}
		if started.Load() && !stopped.Load() {
			t.Fatalf("expected stop after start")
		}
	})

	t.Run("stop failure is propagated on otherwise clean exit", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/Users/test-user/Items/vid1":
				_ = json.NewEncoder(w).Encode(embyItem{
					ID: "vid1", Type: "Movie", MediaType: "Video", RunTimeTicks: totalTicks,
					MediaSources: []embyMediaSource{{ID: "src1", Container: "mp4", Size: int64(len(mp4Data)), RunTimeTicks: totalTicks, SupportsDirectPlay: true}},
				})
			case "/Items/vid1/PlaybackInfo":
				_ = json.NewEncoder(w).Encode(embyPlaybackInfoResp{
					PlaySessionID: "sess-stop-fail",
					MediaSources:  []embyMediaSource{{ID: "src1", Container: "mp4", Size: int64(len(mp4Data)), RunTimeTicks: totalTicks, SupportsDirectPlay: true}},
				})
			case "/Sessions/Playing":
				w.WriteHeader(http.StatusNoContent)
			case "/Sessions/Playing/Stopped":
				w.WriteHeader(http.StatusForbidden)
			case "/Videos/vid1/stream.mp4":
				w.Header().Set("Content-Type", "video/mp4")
				http.ServeContent(w, r, "stream.mp4", time.Time{}, bytes.NewReader(mp4Data))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		d := newTestEmby(srv)
		err := d.KeepalivePlay(context.Background(), ka.Video{ID: "vid1", SourceID: "src1", Ticks: totalTicks}, 0, nil)
		if !errors.Is(err, ka.ErrAuth) {
			t.Fatalf("expected deferred stop ErrAuth to propagate, got %v", err)
		}
	})

	t.Run("upstream 429 before first read does not send start and returns RetryAfterError", func(t *testing.T) {
		var started atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/Users/test-user/Items/vid1":
				_ = json.NewEncoder(w).Encode(embyItem{
					ID: "vid1", Type: "Movie", MediaType: "Video", RunTimeTicks: totalTicks,
					MediaSources: []embyMediaSource{{ID: "src1", Container: "mp4", Size: int64(len(mp4Data)), RunTimeTicks: totalTicks, SupportsDirectPlay: true}},
				})
			case "/Items/vid1/PlaybackInfo":
				_ = json.NewEncoder(w).Encode(embyPlaybackInfoResp{
					PlaySessionID: "sess-429",
					MediaSources:  []embyMediaSource{{ID: "src1", Container: "mp4", Size: int64(len(mp4Data)), RunTimeTicks: totalTicks, SupportsDirectPlay: true}},
				})
			case "/Sessions/Playing":
				started.Store(true)
				w.WriteHeader(http.StatusNoContent)
			case "/Videos/vid1/stream.mp4":
				w.Header().Set("Retry-After", "17")
				w.WriteHeader(http.StatusTooManyRequests)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		d := newTestEmby(srv)
		err := d.KeepalivePlay(context.Background(), ka.Video{ID: "vid1", SourceID: "src1", Ticks: totalTicks}, 0, nil)
		var ra *ka.RetryAfterError
		if !errors.As(err, &ra) || ra.After != 17*time.Second {
			t.Fatalf("expected RetryAfterError(17s), got %T %v", err, err)
		}
		if started.Load() {
			t.Fatalf("must not report start before first successful media read")
		}
	})

	t.Run("source changed returns ErrMedia", func(t *testing.T) {
		srv := newKeepaliveMockPlayServer(t, "vid1", "src-other", totalTicks, mp4Data, nil)
		defer srv.Close()
		d := newTestEmby(srv)
		err := d.KeepalivePlay(context.Background(), ka.Video{ID: "vid1", SourceID: "src1", Ticks: totalTicks}, 0, nil)
		if !errors.Is(err, ka.ErrMedia) {
			t.Fatalf("expected ErrMedia, got %v", err)
		}
	})

	t.Run("external redirect strips secrets", func(t *testing.T) {
		var leaked atomic.Bool
		ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("api_key") != "" ||
				r.Header.Get("X-Emby-Authorization") != "" ||
				r.Header.Get("Authorization") != "" ||
				r.Header.Get("X-Emby-Token") != "" ||
				r.Header.Get("Cookie") != "" ||
				r.Header.Get("Referer") != "" {
				leaked.Store(true)
			}
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "stream.mp4", time.Time{}, bytes.NewReader(mp4Data))
		}))
		defer ext.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/Users/test-user/Items/vid1":
				_ = json.NewEncoder(w).Encode(embyItem{
					ID: "vid1", Type: "Movie", MediaType: "Video", RunTimeTicks: totalTicks,
					MediaSources: []embyMediaSource{{ID: "src1", Container: "mp4", Size: int64(len(mp4Data)), RunTimeTicks: totalTicks, SupportsDirectPlay: true}},
				})
			case "/Items/vid1/PlaybackInfo":
				_ = json.NewEncoder(w).Encode(embyPlaybackInfoResp{
					PlaySessionID: "sess-redir",
					MediaSources:  []embyMediaSource{{ID: "src1", Container: "mp4", Size: int64(len(mp4Data)), RunTimeTicks: totalTicks, SupportsDirectPlay: true}},
				})
			case "/Sessions/Playing", "/Sessions/Playing/Stopped":
				w.WriteHeader(http.StatusNoContent)
			case "/Videos/vid1/stream.mp4":
				http.Redirect(w, r, ext.URL+"/cdn.mp4?api_key=leaked-token", http.StatusFound)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		d := newTestEmby(srv)
		if err := d.KeepalivePlay(context.Background(), ka.Video{ID: "vid1", SourceID: "src1", Ticks: totalTicks}, 0, nil); err != nil {
			t.Fatalf("KeepalivePlay with external redirect failed: %v", err)
		}
		if leaked.Load() {
			t.Fatalf("secrets leaked to external redirect target")
		}
	})

	t.Run("relay rejects bad token and method", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(mp4Data)
		}))
		defer srv.Close()
		d := newTestEmby(srv)
		relay, err := d.startKeepaliveRelay(context.Background(), srv.URL+"/file.mp4", "mp4", 0)
		if err != nil {
			t.Fatal(err)
		}
		defer relay.Close()

		badURL := strings.Replace(relay.URL, relay.token, "wrong-token", 1)
		resp, err := http.Get(badURL)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("bad token status = %d, want 404", resp.StatusCode)
		}

		req, _ := http.NewRequest(http.MethodPost, relay.URL, nil)
		resp2, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("POST status = %d, want 405", resp2.StatusCode)
		}
	})
}

func TestKeepalivePlayCancelAndTruncated(t *testing.T) {
	setTestFFmpegPath(t, "ffmpeg")
	mp4Data, totalTicks := generateTestMP4(t, 4, true)

	t.Run("context cancel sends stop promptly", func(t *testing.T) {
		var stopped atomic.Bool
		srv := newKeepaliveMockPlayServer(t, "vid1", "src1", totalTicks, mp4Data, func(event string, _ embyPlaybackReport) {
			if event == "stop" {
				stopped.Store(true)
			}
		})
		defer srv.Close()
		d := newTestEmby(srv)
		ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := d.KeepalivePlay(ctx, ka.Video{ID: "vid1", SourceID: "src1", Ticks: totalTicks}, 0, nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("cancel took too long: %s", elapsed)
		}
		if !stopped.Load() {
			t.Fatalf("expected stop report after context cancel")
		}
	})

	t.Run("truncated mp4 fails near-EOF check", func(t *testing.T) {
		// Claim duration is 30s while MP4 is only 4s.
		longTicks := int64(30) * ticksPerSecond
		srv := newKeepaliveMockPlayServer(t, "vid1", "src1", longTicks, mp4Data, nil)
		defer srv.Close()
		d := newTestEmby(srv)
		err := d.KeepalivePlay(context.Background(), ka.Video{ID: "vid1", SourceID: "src1", Ticks: longTicks}, 0, nil)
		if !errors.Is(err, ka.ErrMedia) {
			t.Fatalf("expected ErrMedia for truncated/short playback, got %v", err)
		}
	})
}

func TestKeepalivePlayExternalAPIErrorAndRedaction(t *testing.T) {
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("external host should not be contacted for API call")
	}))
	defer ext.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, ext.URL+"/api", http.StatusFound)
	}))
	defer srv.Close()
	d := newTestEmby(srv)
	_, err := d.KeepaliveHistory(context.Background())
	if err == nil {
		t.Fatal("expected error for external API redirect")
	}
	if strings.Contains(err.Error(), "api_key=") && !strings.Contains(err.Error(), "api_key=[redacted]") {
		t.Fatalf("error leaked raw api_key: %v", err)
	}
	_ = strconv.Itoa(0)
}

func TestKeepalivePlayMissingFFmpeg(t *testing.T) {
	setTestFFmpegPath(t, "/nonexistent/ffmpeg-binary-for-test")
	d := &Emby{}
	err := d.KeepalivePlay(context.Background(), ka.Video{ID: "vid1", SourceID: "src1", Ticks: 10 * ticksPerSecond}, 0, nil)
	if !errors.Is(err, ka.ErrFFmpeg) {
		t.Fatalf("expected ErrFFmpeg, got %v", err)
	}
}

func TestKeepaliveFFmpegWhitelistArgs(t *testing.T) {
	args := buildKeepaliveFFmpegArgs("http://127.0.0.1:1234/tok/media.mp4", "mp4", 5*ticksPerSecond)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-re",
		"-progress pipe:1",
		"-protocol_whitelist http,tcp",
		"-format_whitelist mov,mp4,m4a,3gp,3g2,mj2",
		"-enable_drefs 0",
		"-ss 5.000",
		"-c copy",
		"-f null -",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in ffmpeg args: %s", want, joined)
		}
	}
}

func newKeepaliveMockPlayServer(t *testing.T, itemID, sourceID string, totalTicks int64, data []byte, onEvent func(string, embyPlaybackReport)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/test-user/Items/" + itemID:
			_ = json.NewEncoder(w).Encode(embyItem{
				ID: itemID, Name: "Clip", Type: "Movie", MediaType: "Video", RunTimeTicks: totalTicks,
				MediaSources: []embyMediaSource{{
					ID: sourceID, Container: "mp4", Size: int64(len(data)), RunTimeTicks: totalTicks,
					SupportsDirectPlay: true, SupportsDirectStream: true,
				}},
			})
		case "/Items/" + itemID + "/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(embyPlaybackInfoResp{
				PlaySessionID: "sess-" + itemID,
				MediaSources: []embyMediaSource{{
					ID: sourceID, Container: "mp4", Size: int64(len(data)), RunTimeTicks: totalTicks,
					SupportsDirectPlay: true, SupportsDirectStream: true,
				}},
			})
		case "/Sessions/Playing":
			var rep embyPlaybackReport
			_ = json.NewDecoder(r.Body).Decode(&rep)
			if onEvent != nil {
				onEvent("start", rep)
			}
			w.WriteHeader(http.StatusNoContent)
		case "/Sessions/Playing/Progress":
			var rep embyPlaybackReport
			_ = json.NewDecoder(r.Body).Decode(&rep)
			if onEvent != nil {
				onEvent("progress", rep)
			}
			w.WriteHeader(http.StatusNoContent)
		case "/Sessions/Playing/Stopped":
			var rep embyPlaybackReport
			_ = json.NewDecoder(r.Body).Decode(&rep)
			if onEvent != nil {
				onEvent("stop", rep)
			}
			w.WriteHeader(http.StatusNoContent)
		case "/Videos/" + itemID + "/stream.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "stream.mp4", time.Time{}, bytes.NewReader(data))
		default:
			http.NotFound(w, r)
		}
	}))
}

func ptrInt(v int) *int { return &v }

func TestKeepaliveRedactsRepeatedCredentials(t *testing.T) {
	msg := "https://server/path?api_key=one&Api_Key=two X-Emby-Token=three"
	if got := sanitizeErrorText(msg); got != "https://server/path?api_key=[redacted]&Api_Key=[redacted] X-Emby-Token=[redacted]" {
		t.Fatal(got)
	}
}

func TestKeepalivePickStrmSizeAndExternalHead403(t *testing.T) {
	const tenMin = 10 * 60 * ticksPerSecond
	const oversized = int64(1782653897) // ~1.66 GiB
	const okSize = int64(50 * 1024 * 1024)

	// External presigned CDN: rejects HEAD with 403, serves GET Range 206, and returns 403 on dead links.
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dead.mp4":
			w.WriteHeader(http.StatusForbidden)
		case "/big.mp4":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", oversized))
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte{0})
		case "/small.mp4":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", okSize))
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte{0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ext.Close()

	items := map[string]embyItem{
		"strm-big": {
			ID: "strm-big", Name: "BigStrm", Type: "Episode", MediaType: "Video",
			Path: "/media/big.strm", Size: 349, RunTimeTicks: tenMin,
			MediaSources: []embyMediaSource{{
				ID: "ms-big", Container: "mp4", Protocol: "Http",
				SupportsDirectPlay: true, SupportsDirectStream: true,
			}},
		},
		"strm-dead": {
			ID: "strm-dead", Name: "DeadStrm", Type: "Episode", MediaType: "Video",
			Path: "/media/dead.strm", Size: 320, RunTimeTicks: tenMin,
			MediaSources: []embyMediaSource{{
				ID: "ms-dead", Container: "mp4", Protocol: "Http",
				SupportsDirectPlay: true, SupportsDirectStream: true,
			}},
		},
		"strm-ok": {
			ID: "strm-ok", Name: "SmallStrm", Type: "Episode", MediaType: "Video",
			Path: "/media/small.strm", Size: 340, RunTimeTicks: tenMin,
			MediaSources: []embyMediaSource{{
				ID: "ms-ok", Container: "mp4", Protocol: "Http",
				SupportsDirectPlay: true, SupportsDirectStream: true,
			}},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/test-user/Items":
			list := []embyItem{items["strm-big"], items["strm-dead"], items["strm-ok"]}
			_ = json.NewEncoder(w).Encode(listResp{TotalRecordCount: ptrInt(len(list)), Items: list})
		case "/Users/test-user/Items/strm-big":
			_ = json.NewEncoder(w).Encode(items["strm-big"])
		case "/Users/test-user/Items/strm-dead":
			_ = json.NewEncoder(w).Encode(items["strm-dead"])
		case "/Users/test-user/Items/strm-ok":
			_ = json.NewEncoder(w).Encode(items["strm-ok"])
		case "/Videos/strm-big/stream.mp4":
			http.Redirect(w, r, ext.URL+"/big.mp4", http.StatusFound)
		case "/Videos/strm-dead/stream.mp4":
			http.Redirect(w, r, ext.URL+"/dead.mp4", http.StatusFound)
		case "/Videos/strm-ok/stream.mp4":
			http.Redirect(w, r, ext.URL+"/small.mp4", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := newTestEmby(srv)
	cfg := ka.Config{MinMinutes: 5, MaxMinutes: 25, MaxMB: 100, PreferPlayed: false}
	v, err := d.KeepalivePick(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("KeepalivePick() unexpected error = %v", err)
	}
	if v.ID != "strm-ok" || v.Size != okSize {
		t.Fatalf("KeepalivePick() = %+v, want strm-ok with probed size %d", v, okSize)
	}

	// Same-origin Emby 403 on both HEAD and GET Range must still report ErrAuth.
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/test-user/Items":
			_ = json.NewEncoder(w).Encode(listResp{TotalRecordCount: ptrInt(1), Items: []embyItem{items["strm-ok"]}})
		case "/Users/test-user/Items/strm-ok":
			_ = json.NewEncoder(w).Encode(items["strm-ok"])
		case "/Videos/strm-ok/stream.mp4":
			w.WriteHeader(http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer authSrv.Close()

	dAuth := newTestEmby(authSrv)
	if _, err := dAuth.KeepalivePick(context.Background(), cfg, nil); !errors.Is(err, ka.ErrAuth) {
		t.Fatalf("same-origin 403 KeepalivePick() error = %v, want ErrAuth", err)
	}
}

func TestKeepalivePlayExternal403DoesNotReturnErrAuth(t *testing.T) {
	setTestFFmpegPath(t, "ffmpeg")
	const totalTicks = 10 * ticksPerSecond

	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer ext.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/test-user/Items/vid1":
			_ = json.NewEncoder(w).Encode(embyItem{
				ID: "vid1", Type: "Movie", MediaType: "Video", RunTimeTicks: totalTicks,
				MediaSources: []embyMediaSource{{ID: "src1", Container: "mp4", Size: 10 << 20, RunTimeTicks: totalTicks, SupportsDirectPlay: true}},
			})
		case "/Items/vid1/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(embyPlaybackInfoResp{
				PlaySessionID: "sess-ext-403",
				MediaSources:  []embyMediaSource{{ID: "src1", Container: "mp4", Size: 10 << 20, RunTimeTicks: totalTicks, SupportsDirectPlay: true}},
			})
		case "/Videos/vid1/stream.mp4":
			http.Redirect(w, r, ext.URL+"/forbidden.mp4", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := newTestEmby(srv)
	err := d.KeepalivePlay(context.Background(), ka.Video{ID: "vid1", SourceID: "src1", Ticks: totalTicks}, 0, nil)
	if !errors.Is(err, ka.ErrMedia) || errors.Is(err, ka.ErrAuth) {
		t.Fatalf("external CDN 403 KeepalivePlay() error = %v, want ErrMedia (not ErrAuth)", err)
	}
}

func TestIsNearEOFAllowsRoundedMetadataDuration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pos   int64
		total int64
		want  bool
	}{
		{"strm 32m40s vs rounded 33m00s", 19603200000, 19800000000, true},
		{"exact 90 percent threshold", 1782 * ticksPerSecond, 1980 * ticksPerSecond, true},
		{"below 90 percent rejected", 1750 * ticksPerSecond, 1980 * ticksPerSecond, false},
		{"truncated 4s of 30s rejected", 4 * ticksPerSecond, 30 * ticksPerSecond, false},
		{"short 3s clip half-second floor", 25 * (ticksPerSecond / 10), 3 * ticksPerSecond, true},
		{"zero rejected", 0, 100 * ticksPerSecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isNearEOF(tc.pos, tc.total); got != tc.want {
				t.Fatalf("isNearEOF(%d, %d) = %v, want %v", tc.pos, tc.total, got, tc.want)
			}
		})
	}
}
