package keepalive

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"time"

	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

const ticksPerSecond = int64(10_000_000)

var keepaliveLogSecret = regexp.MustCompile(`(?i)(api_key|x-emby-token|x-mediabrowser-token)=[^&[:space:]"')]*`)

func sanitizeLogError(err error) string {
	if err == nil {
		return ""
	}
	return keepaliveLogSecret.ReplaceAllString(err.Error(), "$1=[redacted]")
}

func isNearEOF(position, total int64) bool {
	if position <= 0 || total <= 0 {
		return false
	}
	tolerance := total / 10
	if tolerance > 5*ticksPerSecond {
		tolerance = 5 * ticksPerSecond
	}
	if total > ticksPerSecond && tolerance < ticksPerSecond/2 {
		tolerance = ticksPerSecond / 2
	}
	return position >= total-tolerance
}

func (st *State) clearVideo() {
	st.Video = Video{}
	st.Position = 0
	st.Bytes = 0
	st.VerifySince = time.Time{}
}
func (st *State) remember() {
	if st.Video.ID != "" {
		st.Recent = append([]string{st.Video.ID}, st.Recent...)
		st.Recent = st.Recent[:min(5, len(st.Recent))]
	}
}
func (s *Service) checkpoint(m *mount, st State) error {
	if err := s.save(m, st); err != nil {
		return err
	}
	s.mu.Lock()
	m.state = st
	s.mu.Unlock()
	return nil
}

var errPending = errors.New("history not yet updated")
var errUnconfirmed = errors.New("history verification failed")

func (s *Service) execute(ctx context.Context, m *mount, j *job, st State, mode string) {
	previous := st
	if time.Now().Format(time.DateOnly) != st.Day {
		st.Today = 0
	}
	entry := EmbyKeepaliveLog{Started: time.Now().UTC(), StorageID: m.id, Retry: st.Today, Name: st.Video.Name}
	outcome, err := s.attempt(ctx, m, &st, mode, &entry)
	now := time.Now().UTC()
	entry.Ended = now
	switch {
	case ctx.Err() != nil:
		s.mu.Lock()
		manual := j.manualCancel
		s.mu.Unlock()
		if manual {
			st.Next = m.cfg.next(st.Last, now)
			if !st.VerifySince.IsZero() {
				st.Next = now.Add(5 * time.Minute)
			} else {
				st.clearVideo()
			}
			st.Status = "scheduled"
			st.Reason = "已手动取消"
			entry.Result = "cancelled"
		} else {
			st.Next = previous.Next
			st.Status = previous.Status
			st.Reason = "任务中断，等待恢复"
			if st.Video.ID != "" {
				st.Next = now.Add(time.Minute)
				st.Status = "retry"
			}
			entry.Result = "interrupted"
		}
	case errors.Is(err, errPending):
		st.Status = "verifying"
		st.Reason = "等待 Emby 更新观看记录"
		st.Next = now.Add(2 * time.Minute)
		entry.Result = st.Status
	case err != nil:
		s.failure(m, &st, err, now)
		entry.Result = "failed"
	default:
		entry.Result = outcome
		if outcome == "success" || outcome == "watched" {
			if outcome == "success" {
				st.remember()
				st.Last = st.VerifySince
			}
			if st.Alert {
				s.emit(m, "recovered", "Emby 保活恢复正常", "已核验观看记录")
			}
			if outcome == "success" {
				s.emit(m, "success", "Emby 保活成功", "视频已读完，观看历史已更新")
			}
			st.Alert = false
			st.Warning = ""
			st.Failures = 0
			st.Today = 0
			st.Reason = ""
			st.clearVideo()
			st.Next = m.cfg.next(st.Last, now)
			st.Status = "scheduled"
		} else if previous.Status == "pending" || (previous.Status == "retry" && previous.LastCheck.IsZero() && previous.Video.ID == "") {
			// After a failed initial history lookup, the expired retry time
			// belongs to the lookup, not to the first playback.
			st.Failures = 0
			st.Today = 0
			st.Next = m.cfg.next(st.Last, now)
			st.Status = "scheduled"
			st.Reason = ""
		} else {
			st.Status = previous.Status
		}
	}
	entry.Reason = st.Reason
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&entry).Error; err != nil {
			return err
		}
		return tx.Save(&EmbyKeepaliveState{StorageID: m.id, State: st}).Error
	}); err != nil {
		log.Error("keepalive result: ", err)
	}
	s.mu.Lock()
	m.state = st
	s.mu.Unlock()
}

func (s *Service) attempt(ctx context.Context, m *mount, st *State, mode string, entry *EmbyKeepaliveLog) (string, error) {
	cfg, p := m.cfg, m.provider
	first := st.Status == "pending" || st.LastCheck.IsZero() && st.Video.ID == ""
	// A delayed history response must never start another stream.
	if !st.VerifySince.IsZero() {
		return verify(ctx, p, st)
	}
	if first || mode == "check" || (mode == "auto" && cfg.ResetOnWatch && st.Video.ID == "") {
		st.Status = "checking"
		if err := s.checkpoint(m, *st); err != nil {
			return "", err
		}
		check, stop := context.WithTimeout(ctx, time.Minute)
		last, err := p.KeepaliveHistory(check)
		stop()
		if err != nil {
			return "", err
		}
		now := time.Now().UTC()
		st.LastCheck = now
		if !last.After(now) && last.After(st.Last) && st.Video.ID == "" && mode != "run" {
			st.Last = last.UTC()
			return "watched", nil
		}
		if mode == "check" || (first && mode != "run") {
			return "checked", nil
		}
	}
	if st.Video.ID == "" {
		st.Status = "picking"
		st.Reason = ""
		if err := s.checkpoint(m, *st); err != nil {
			return "", err
		}
		pick, stop := context.WithTimeout(ctx, 2*time.Minute)
		v, err := p.KeepalivePick(pick, cfg, st.Recent)
		stop()
		if err != nil {
			return "", err
		}
		st.Video = v
	}
	entry.Name = st.Video.Name
	st.Video.Limit = int64(cfg.MaxMB) * 1024 * 1024
	st.Status = "playing"
	st.Reason = ""
	st.Bytes = 0
	if err := s.checkpoint(m, *st); err != nil {
		return "", err
	}
	play, cancel := context.WithTimeout(ctx, time.Duration(cfg.MaxMinutes+10)*time.Minute)
	defer cancel()
	offset := st.Position
	lastSave := time.Now()
	err := p.KeepalivePlay(play, st.Video, offset, func(position, bytes int64) {
		st.Position = max(st.Position, position)
		st.Bytes = bytes
		entry.Bytes = bytes
		entry.Played = st.Position - offset
		s.mu.Lock()
		m.state.Position = st.Position
		m.state.Bytes = st.Bytes
		s.mu.Unlock()
		if time.Since(lastSave) >= 10*time.Second {
			if err := s.checkpoint(m, *st); err != nil {
				log.Error("keepalive progress: ", err)
				cancel()
			}
			lastSave = time.Now()
		}
	})
	if err != nil {
		// If the final stop response was lost, verify history before any replay.
		if isNearEOF(st.Position, st.Video.Ticks) && !errors.Is(err, ErrMedia) {
			st.VerifySince = time.Now().UTC()
		}
		return "", err
	}
	st.VerifySince = time.Now().UTC()
	st.Status = "verifying"
	if err := s.checkpoint(m, *st); err != nil {
		return "", err
	}
	return verify(ctx, p, st)
}
func verify(ctx context.Context, p Provider, st *State) (string, error) {
	check, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	ok, err := p.KeepaliveVerify(check, st.Video)
	if err != nil {
		return "", err
	}
	if ok {
		return "success", nil
	}
	if time.Since(st.VerifySince) < 10*time.Minute {
		return "", errPending
	}
	return "", errUnconfirmed
}

func (s *Service) failure(m *mount, st *State, err error, now time.Time) {
	cfg := m.cfg
	videoName, videoID := st.Video.Name, st.Video.ID
	st.Failures++
	today := now.Local().Format(time.DateOnly)
	if st.Day != today {
		st.Day = today
		st.Today = 0
	}
	st.Today++
	st.Status = "retry"
	st.Next = retryTime(now, st.Today, cfg.Retries)
	event := ""
	var rate *RetryAfterError
	switch {
	case errors.Is(err, ErrAuth):
		st.Reason = "登录失效或账号无权限"
		event = "auth"
	case errors.Is(err, ErrFFmpeg):
		st.Reason = "FFmpeg 不可用，请检查本地可执行文件路径"
		event = "ffmpeg"
	case errors.Is(err, ErrNoVideo):
		st.Reason = "没有符合条件的可播放视频，请检查目录和筛选条件"
		event = "no_video"
	case errors.As(err, &rate):
		st.Reason = "服务器限流，等待重试"
		if at := now.Add(rate.After); at.After(st.Next) {
			st.Next = at
		}
	case errors.Is(err, errUnconfirmed):
		st.Reason = "播放结束后观看记录仍未更新，将延迟重新选片"
		st.remember()
		st.clearVideo()
	case !st.VerifySince.IsZero():
		st.Reason = "未能确认观看记录，将继续复查"
		st.Status = "verifying"
	case errors.Is(err, ErrMedia):
		st.Reason = "视频不可用，将更换媒体源"
		st.remember()
		st.clearVideo()
	case errors.Is(err, context.DeadlineExceeded):
		st.Reason = "请求或播放超时"
	default:
		st.Reason = "Emby 请求或媒体读取失败"
	}
	if st.VerifySince.IsZero() {
		st.Next = cfg.allowedAfter(st.Next)
	}
	if cfg.Retries == 0 || event == "auth" || event == "ffmpeg" {
		st.Status = "paused"
		st.Next = time.Time{}
	}
	log.Warnf("keepalive storage %d (%s) failed (status=%s, failures=%d, item=%q, item_id=%q): %s: %s",
		m.id, m.path, st.Status, st.Failures, videoName, videoID, st.Reason, sanitizeLogError(err))
	if event == "" && (st.Failures >= 3 || st.Status == "paused") {
		event = "failed"
	}
	if event != "" {
		st.Alert = true
		detail := fmt.Sprintf("%s，连续失败 %d 次", st.Reason, st.Failures)
		if !st.Next.IsZero() {
			detail += "，下次重试 " + st.Next.Local().Format("01-02 15:04 MST")
		}
		s.emit(m, event, "Emby 保活异常", detail)
	}
}
func retryTime(now time.Time, count, limit int) time.Time {
	if count > limit {
		d := now.Local().AddDate(0, 0, 1)
		return time.Date(d.Year(), d.Month(), d.Day(), 0, rand.IntN(60), rand.IntN(60), 0, time.Local).UTC()
	}
	bounds := [][2]int{{15, 45}, {60, 180}, {240, 480}}
	pair := bounds[min(max(count-1, 0), 2)]
	return now.Add(time.Duration(pair[0]*60+rand.IntN((pair[1]-pair[0])*60)) * time.Second)
}
