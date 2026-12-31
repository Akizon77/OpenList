package keepalive

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

func TestCalendar(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.Windows = "08:00-08:04,20:00-20:04"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 11, 14, 23, 11, 0, time.Local)
	dates := map[int]bool{}
	for range 400 {
		at := cfg.next(start, start).Local()
		if at.Before(midnight(start).AddDate(0, 0, 15)) || !at.Before(midnight(start).AddDate(0, 0, 29)) || (at.Hour() != 8 && at.Hour() != 20) || at.Minute() > 4 {
			t.Fatal(at)
		}
		dates[at.Day()] = true
	}
	if len(dates) != 14 {
		t.Fatal(dates)
	}
	for _, last := range []time.Time{{}, start.AddDate(0, 0, -29), start.AddDate(0, 0, -32)} {
		at := cfg.next(last, start)
		if at.Before(start) || at.After(start.Add(24*time.Hour)) {
			t.Fatal(at)
		}
	}
	if at := cfg.allowedAfter(start).Local(); at.Hour() != 20 || at.Minute() != 0 {
		t.Fatal(at)
	}
	cfg.Windows = "25:00-26:00"
	if cfg.Validate() == nil {
		t.Fatal("accepted bad window")
	}
	cfg = DefaultConfig()
	cfg.Enabled = true
	cfg.Latest = cfg.Days
	if cfg.Validate() == nil {
		t.Fatal("no safety margin")
	}
}

type stub struct {
	account    string
	last       time.Time
	historyErr error
	plays      atomic.Int32
	verified   atomic.Bool
	block      chan struct{}
	failed     error
}

func (p *stub) KeepaliveAccount() string                            { return p.account }
func (p *stub) KeepaliveHistory(context.Context) (time.Time, error) { return p.last, p.historyErr }
func (p *stub) KeepalivePick(context.Context, Config, []string) (Video, error) {
	return Video{ID: "movie", Name: "test", Ticks: 900000000}, nil
}
func (p *stub) KeepalivePlay(ctx context.Context, v Video, offset int64, f func(int64, int64)) error {
	p.plays.Add(1)
	if errors.Is(p.failed, ErrFFmpeg) {
		return p.failed
	}
	if p.block != nil {
		close(p.block)
		<-ctx.Done()
		return ctx.Err()
	}
	f(v.Ticks, 3456)
	return p.failed
}
func (p *stub) KeepaliveVerify(context.Context, Video) (bool, error) { return p.verified.Load(), nil }

func service(t *testing.T) (*Service, Config, chan string) {
	d, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sql, _ := d.DB()
	sql.SetMaxOpenConns(1)
	t.Cleanup(func() { sql.Close() })
	if err := d.AutoMigrate(&EmbyKeepaliveState{}, &EmbyKeepaliveLog{}); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	close(ready)
	s := new(Service)
	events := make(chan string, 32)
	s.Start(d, ready, func(_ uint, e, _, _ string) error { events <- e; return nil })
	t.Cleanup(s.Stop)
	c := DefaultConfig()
	c.Enabled = true
	c.Windows = "00:00-23:59"
	return s, c, events
}
func wait(t *testing.T, s *Service, id uint, status string) Status {
	t.Helper()
	end := time.Now().Add(4 * time.Second)
	for time.Now().Before(end) {
		r := s.Status(id)
		if !r.Running && r.Status == status {
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("wanted %s: %+v", status, s.Status(id))
	return Status{}
}
func TestPendingHistorySurvivesRestart(t *testing.T) {
	s, c, events := service(t)
	p := &stub{account: "a"}
	s.Attach(1, "/a", "", c, p, false)
	st := wait(t, s, 1, "scheduled")
	if st.Next.After(time.Now().Add(24*time.Hour)) || !st.Last.IsZero() {
		t.Fatal(st)
	}
	if err := s.Action(1, "run"); err != nil {
		t.Fatal(err)
	}
	v := wait(t, s, 1, "verifying")
	if !v.Last.IsZero() || v.Bytes != 3456 {
		t.Fatal(v)
	}
	s.Detach(1)
	s.Attach(1, "/renamed", "", c, p, false)
	if got := s.Status(1); !got.Next.Equal(v.Next) {
		t.Fatal(got)
	}
	p.verified.Store(true)
	if err := s.Action(1, "check"); err != nil {
		t.Fatal(err)
	}
	done := wait(t, s, 1, "scheduled")
	if done.Last.IsZero() || p.plays.Load() != 1 || done.Next.Before(time.Now().AddDate(0, 0, 14)) {
		t.Fatal(done)
	}
	select {
	case e := <-events:
		if e != "success" {
			t.Fatal(e)
		}
	default:
		t.Fatal("missing success")
	}
}
func TestInitialHistoryRetrySchedulesFirstPlayback(t *testing.T) {
	s, c, _ := service(t)
	p := &stub{account: "a", historyErr: errors.New("temporary error")}
	slot := time.Now().Add(2 * time.Hour).Format("15:04")
	c.Windows = slot + "-" + slot
	s.Attach(1, "/a", "", c, p, false)
	wait(t, s, 1, "retry")
	s.mu.Lock()
	p.historyErr = nil
	s.mounts[1].state.Next = time.Now().Add(-time.Second)
	s.mu.Unlock()
	s.signal()
	st := wait(t, s, 1, "scheduled")
	if st.Failures != 0 || st.Next.Local().Format("15:04") != slot || p.plays.Load() != 0 {
		t.Fatal(st)
	}
}

func TestConcurrencyAndCancel(t *testing.T) {
	s, c, _ := service(t)
	var mocks []*stub
	for i, k := range []string{"same", "same", "other", "third"} {
		p := &stub{account: k, block: make(chan struct{})}
		mocks = append(mocks, p)
		s.Attach(uint(i+1), "/"+k, "", c, p, false)
		wait(t, s, uint(i+1), "scheduled")
	}
	for _, id := range []uint{1, 3} {
		if err := s.Action(id, "run"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-mocks[id-1].block:
		case <-time.After(2 * time.Second):
			t.Fatal("not running")
		}
		if id == 1 && s.Action(2, "run") == nil {
			t.Fatal("duplicate account admitted")
		}
	}
	if s.Action(4, "run") == nil {
		t.Fatal("third task admitted")
	}
	if err := s.Action(1, "cancel"); err != nil {
		t.Fatal(err)
	}
	if st := wait(t, s, 1, "scheduled"); !st.Last.IsZero() || st.Film != "" {
		t.Fatal(st)
	}
	s.Detach(3)
	if s.Status(3).Status != "disabled" {
		t.Fatal("still attached")
	}
}
func TestFailureAndExpiry(t *testing.T) {
	s, c, events := service(t)
	last := time.Now().UTC().AddDate(0, 0, -28)
	p := &stub{account: "a", last: last, failed: ErrFFmpeg}
	s.Attach(1, "/a", "", c, p, false)
	st := wait(t, s, 1, "scheduled")
	if !st.Last.Equal(last) || p.plays.Load() != 0 {
		t.Fatal(st)
	}
	s.tick(time.Now())
	if err := s.Action(1, "run"); err != nil {
		t.Fatal(err)
	}
	st = wait(t, s, 1, "paused")
	if !st.Last.Equal(last) || !st.Next.IsZero() {
		t.Fatal(st)
	}
	if err := s.Action(1, "check"); err != nil {
		t.Fatal(err)
	}
	if st = wait(t, s, 1, "paused"); !st.Next.IsZero() {
		t.Fatal("history check resumed paused playback", st)
	}
	for _, want := range []string{"expiring", "ffmpeg"} {
		select {
		case e := <-events:
			if e != want {
				t.Fatal(e)
			}
		default:
			t.Fatal(want)
		}
	}
	var r State
	m := &mount{cfg: c}
	now := time.Date(2026, 12, 11, 13, 0, 0, 0, time.Local)
	for range 4 {
		s.failure(m, &r, errors.New("network"), now)
	}
	if !r.Next.After(now.Add(10*time.Hour)) || r.Next.Local().Day() != 12 {
		t.Fatal(r)
	}
	s.failure(m, &r, &RetryAfterError{48 * time.Hour}, now)
	if r.Next.Before(now.Add(48 * time.Hour)) {
		t.Fatal("ignored retry-after")
	}
}

type liveStub struct {
	stub
	pickStarted  chan struct{}
	pickRelease  chan struct{}
	playProgress chan struct{}
	playRelease  chan struct{}
}

func (p *liveStub) KeepalivePick(ctx context.Context, _ Config, _ []string) (Video, error) {
	if p.pickStarted != nil {
		close(p.pickStarted)
		select {
		case <-p.pickRelease:
		case <-ctx.Done():
			return Video{}, ctx.Err()
		}
	}
	return Video{ID: "movie", Name: "live-clip", Ticks: 600 * ticksPerSecond}, nil
}

func (p *liveStub) KeepalivePlay(ctx context.Context, v Video, offset int64, f func(int64, int64)) error {
	p.plays.Add(1)
	f(120*ticksPerSecond, 4096)
	if p.playProgress != nil {
		close(p.playProgress)
		select {
		case <-p.playRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f(v.Ticks-ticksPerSecond, 8192) // near EOF (1s short of duration)
	return p.failed
}

func TestLiveProgressPickingStatusAndFailureLog(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.StandardLogger().Out
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	s, c, _ := service(t)
	p := &liveStub{
		stub:         stub{account: "live", failed: errors.New("stop failed: api_key=supersecret")},
		pickStarted:  make(chan struct{}),
		pickRelease:  make(chan struct{}),
		playProgress: make(chan struct{}),
		playRelease:  make(chan struct{}),
	}
	s.Attach(1, "/live", "", c, p, false)
	wait(t, s, 1, "scheduled")

	if err := s.Action(1, "run"); err != nil {
		t.Fatal(err)
	}
	<-p.pickStarted
	if st := s.Status(1); st.Status != "picking" || !st.Running {
		t.Fatalf("expected picking status during KeepalivePick, got %+v", st)
	}
	close(p.pickRelease)

	<-p.playProgress
	// Live progress must be visible immediately without waiting for the 10s DB checkpoint.
	if st := s.Status(1); st.Status != "playing" || st.Position != 120*ticksPerSecond || st.Bytes != 4096 {
		t.Fatalf("expected immediate in-memory progress, got %+v", st)
	}
	close(p.playRelease)

	// Near-EOF stop error should transition to verifying instead of replaying from scratch.
	st := wait(t, s, 1, "verifying")
	if st.Failures != 1 {
		t.Fatalf("expected 1 failure recorded, got %+v", st)
	}
	logged := logBuf.String()
	if !strings.Contains(logged, "keepalive storage 1 (/live) failed") || !strings.Contains(logged, "api_key=[redacted]") {
		t.Fatalf("expected sanitized failure log, got %q", logged)
	}
	if strings.Contains(logged, "supersecret") {
		t.Fatalf("failure log leaked secret: %q", logged)
	}
}
