package keepalive

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// Store the whole checkpoint together. Restart must never combine an old
// position with a new item or generate a second schedule for the same cycle.
type EmbyKeepaliveState struct {
	StorageID uint  `gorm:"primaryKey;autoIncrement:false"`
	State     State `gorm:"serializer:json;type:text"`
}
type State struct {
	Scope       string    `json:"scope"`
	Config      Config    `json:"config"`
	Last        time.Time `json:"last"`
	Next        time.Time `json:"next"`
	LastCheck   time.Time `json:"last_check"`
	Status      string    `json:"status"`
	Reason      string    `json:"reason"`
	Failures    int       `json:"failures"`
	Day         string    `json:"day"`
	Today       int       `json:"today"`
	Warning     string    `json:"warning"`
	Alert       bool      `json:"alert"`
	Recent      []string  `json:"recent"`
	Video       Video     `json:"video"`
	Position    int64     `json:"position"`
	Bytes       int64     `json:"bytes"`
	VerifySince time.Time `json:"verify_since"`
}
type EmbyKeepaliveLog struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	StorageID uint      `json:"storage_id" gorm:"index"`
	Started   time.Time `json:"started" gorm:"index"`
	Ended     time.Time `json:"ended"`
	Name      string    `json:"name" gorm:"type:text"`
	Bytes     int64     `json:"bytes"`
	Played    int64     `json:"played"`
	Retry     int       `json:"retry"`
	Result    string    `json:"result"`
	Reason    string    `json:"reason"`
}
type Notify func(id uint, event, title, message string) error
type mount struct {
	id            uint
	path, account string
	cfg           Config
	provider      Provider
	state         State
	running       *job
}
type job struct {
	cancel       context.CancelFunc
	done         chan struct{}
	manualCancel bool
}
type Service struct {
	mu     sync.Mutex
	mounts map[uint]*mount
	db     *gorm.DB
	notify Notify
	ctx    context.Context
	stop   context.CancelFunc
	wake   chan struct{}
	wg     sync.WaitGroup
	ready  bool
}

var Default Service

func (s *Service) Start(db *gorm.DB, loaded <-chan struct{}, notify Notify) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db = db
	s.notify = notify
	s.mounts = make(map[uint]*mount)
	s.wake = make(chan struct{}, 1)
	s.ctx, s.stop = context.WithCancel(context.Background())
	s.ready = false
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		select {
		case <-s.ctx.Done():
			return
		case <-loaded:
		}
		s.mu.Lock()
		s.ready = true
		s.mu.Unlock()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		var cleaned time.Time
		for {
			now := time.Now()
			if now.Sub(cleaned) >= 24*time.Hour {
				if err := db.Where("started < ?", now.UTC().AddDate(0, 0, -90)).Delete(&EmbyKeepaliveLog{}).Error; err != nil {
					log.Warn("keepalive log cleanup: ", err)
				}
				cleaned = now
			}
			s.tick(now)
			select {
			case <-s.ctx.Done():
				return
			case <-s.wake:
			case <-ticker.C:
			}
		}
	}()
}
func (s *Service) Stop() {
	s.mu.Lock()
	if s.stop != nil {
		s.stop()
	}
	s.ready = false
	s.mu.Unlock()
	s.wg.Wait()
}
func (s *Service) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
func (s *Service) Detach(id uint) {
	s.mu.Lock()
	m := s.mounts[id]
	var done chan struct{}
	if m != nil {
		if m.running != nil {
			m.running.cancel()
			done = m.running.done
		}
		delete(s.mounts, id)
	}
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}
func (s *Service) Attach(id uint, path, root string, c Config, p Provider, initFailed bool) {
	if id == 0 {
		return
	}
	s.Detach(id)
	if !c.Enabled {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil || s.ctx.Err() != nil {
		return
	}
	if err := c.Validate(); err != nil {
		log.Warnf("keepalive storage %d: %v", id, err)
		return
	}
	m := &mount{id: id, path: path, provider: p, cfg: c, account: p.KeepaliveAccount()}
	var row EmbyKeepaliveState
	if err := s.db.Where("storage_id = ?", id).Find(&row).Error; err != nil {
		log.Error("keepalive load: ", err)
		return
	}
	scope := fmt.Sprintf("%x", sha256.Sum256([]byte(m.account+"\x00"+root)))
	st := row.State
	now := time.Now().UTC()
	changed := st.Config != c
	if st.Scope != scope {
		st = State{Scope: scope, Status: "pending", Next: now}
	} else if changed {
		prev := st.Config
		if prev.FolderID != c.FolderID || prev.MinMinutes != c.MinMinutes || prev.MaxMinutes != c.MaxMinutes || prev.MaxMB != c.MaxMB {
			st.clearVideo()
		}
		if prev.Days != c.Days || prev.Earliest != c.Earliest || prev.Latest != c.Latest || prev.Windows != c.Windows {
			st.Warning = ""
			if st.VerifySince.IsZero() && st.Video.ID == "" && st.Status != "pending" && st.Status != "paused" {
				st.Next = c.next(st.Last, now)
			}
		}
	}
	st.Config = c
	if initFailed {
		st.Status = "paused"
		st.Reason = "Emby 挂载初始化失败，请检查登录信息"
		st.Next = time.Time{}
		st.Alert = true
		s.emit(m, "auth", "Emby 挂载不可用", st.Reason)
	} else if st.Status == "paused" && (changed || st.Reason == "Emby 挂载初始化失败，请检查登录信息") {
		st.Status = "pending"
		st.Next = now
	} else if st.Status == "playing" || st.Status == "checking" || st.Status == "picking" {
		st.Status = "retry"
		st.Next = now
	}
	m.state = st
	if err := s.save(m, st); err != nil {
		log.Error("keepalive attach: ", err)
		return
	}
	s.mounts[id] = m
	s.signal()
}
func (s *Service) save(m *mount, st State) error {
	return s.db.Save(&EmbyKeepaliveState{StorageID: m.id, State: st}).Error
}
func (s *Service) emit(m *mount, event, title, detail string) {
	if s.notify != nil {
		if err := s.notify(m.id, event, title, fmt.Sprintf("%s · %s", m.path, detail)); err != nil {
			log.Warnf("keepalive notification %d: %v", m.id, err)
		}
	}
}
func (s *Service) tick(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []*mount
	for _, m := range s.mounts {
		st := &m.state
		if m.running != nil {
			continue
		}
		if !st.Last.IsZero() {
			deadline := st.Last.Local().AddDate(0, 0, m.cfg.Days)
			warning, title := "", ""
			if !now.Before(deadline) {
				warning, title = "expired", "Emby 保活已逾期"
			} else if !now.Before(deadline.AddDate(0, 0, -m.cfg.WarnDays)) {
				warning, title = "expiring", "Emby 保活即将到期"
			}
			if warning != "" && warning != st.Warning {
				s.emit(m, warning, title, "预计到期 "+deadline.Format("2006-01-02 15:04 MST"))
				st.Warning = warning
				st.Alert = true
				if err := s.save(m, *st); err != nil {
					log.Error("keepalive deadline: ", err)
				}
			}
		}
		if !st.Next.IsZero() && !st.Next.After(now) {
			if st.Status != "pending" && st.VerifySince.IsZero() && now.Sub(st.Next) > time.Minute {
				if next := m.cfg.allowedAfter(now); next.After(now) {
					st.Next = next
					if err := s.save(m, *st); err != nil {
						log.Error("keepalive postponed: ", err)
					}
					continue
				}
			}
			due = append(due, m)
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].state.Next.Before(due[j].state.Next) })
	for _, m := range due {
		_ = s.launch(m, "auto")
	}
}

func (s *Service) Action(id uint, action string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.mounts[id]
	if m == nil || !s.ready {
		return errors.New("请先启用保活并等待存储加载")
	}
	if action == "cancel" {
		if m.running == nil {
			return errors.New("没有正在运行的任务")
		}
		m.running.manualCancel = true
		m.running.cancel()
		return nil
	}
	if m.running != nil {
		return errors.New("任务运行中")
	}
	switch action {
	case "run", "check":
		return s.launch(m, action)
	case "reschedule":
		st := m.state
		if !st.VerifySince.IsZero() {
			return errors.New("请先验证播放记录")
		}
		st.Next = m.cfg.next(st.Last, time.Now())
		st.Status = "scheduled"
		if err := s.save(m, st); err != nil {
			return err
		}
		m.state = st
		return nil
	default:
		return errors.New("未知操作")
	}
}
func (s *Service) launch(m *mount, mode string) error {
	if !s.ready || s.ctx.Err() != nil {
		return errors.New("调度服务未就绪")
	}
	running := 0
	for _, other := range s.mounts {
		if other.running != nil {
			running++
			if other.account == m.account {
				return errors.New("相同账号已有任务运行中")
			}
		}
	}
	if running >= 2 {
		return errors.New("已有两个任务运行中，请稍后再试")
	}
	ctx, cancel := context.WithCancel(s.ctx)
	j := &job{cancel: cancel, done: make(chan struct{})}
	m.running = j
	st := m.state
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		defer func() {
			s.mu.Lock()
			m.running = nil
			close(j.done)
			s.mu.Unlock()
			s.signal()
		}()
		s.execute(ctx, m, j, st, mode)
	}()
	return nil
}
