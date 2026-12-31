// Package keepalive schedules verified media playback independently of web sessions.
package keepalive

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

var (
	ErrAuth    = errors.New("Emby authentication failed")
	ErrNoVideo = errors.New("no matching video")
	ErrMedia   = errors.New("media unavailable")
	ErrFFmpeg  = errors.New("FFmpeg unavailable")
)

type RetryAfterError struct{ After time.Duration }

func (e *RetryAfterError) Error() string { return "Emby rate limited playback" }

type Config struct {
	Enabled      bool   `json:"keepalive_enabled" default:"false"`
	Days         int    `json:"keepalive_days" type:"number" default:"30"`
	Earliest     int    `json:"keepalive_earliest" type:"number" default:"15"`
	Latest       int    `json:"keepalive_latest" type:"number" default:"28"`
	Windows      string `json:"keepalive_windows" default:"08:00-23:59"`
	MinMinutes   int    `json:"keepalive_min_minutes" type:"number" default:"5"`
	MaxMinutes   int    `json:"keepalive_max_minutes" type:"number" default:"25"`
	MaxMB        int    `json:"keepalive_max_mb" type:"number" default:"500"`
	FolderID     string `json:"keepalive_folder_id"`
	PreferPlayed bool   `json:"keepalive_prefer_played" default:"true"`
	ResetOnWatch bool   `json:"keepalive_reset_on_watch" default:"true"`
	Retries      int    `json:"keepalive_retries" type:"number" default:"3"`
	WarnDays     int    `json:"keepalive_warn_days" type:"number" default:"3"`
}

func DefaultConfig() Config {
	return Config{Days: 30, Earliest: 15, Latest: 28, Windows: "08:00-23:59", MinMinutes: 5, MaxMinutes: 25, MaxMB: 500, PreferPlayed: true, ResetOnWatch: true, Retries: 3, WarnDays: 3}
}

type Video struct {
	ID, Name, SourceID string
	Size, Ticks, Limit int64
	LastPlayed         time.Time
	PlayCount          int
}
type Provider interface {
	KeepaliveAccount() string
	KeepaliveHistory(context.Context) (time.Time, error)
	KeepalivePick(context.Context, Config, []string) (Video, error)
	KeepalivePlay(context.Context, Video, int64, func(int64, int64)) error
	KeepaliveVerify(context.Context, Video) (bool, error)
}

func (c Config) Validate() error {
	if !c.Enabled {
		return nil
	}
	switch {
	case c.Earliest < 1 || c.Earliest > c.Latest || c.Latest >= c.Days || c.Days > 3650:
		return errors.New("保活天数需满足 1 ≤ 最早 ≤ 最晚 < 周期 ≤ 3650")
	case c.MinMinutes < 1 || c.MinMinutes > c.MaxMinutes || c.MaxMinutes > 1440 || c.MaxMB < 1 || c.MaxMB > 102400:
		return errors.New("请检查保活视频时长 (1–1440 分钟) 和大小 (1–102400 MB)")
	case c.Retries < 0 || c.Retries > 8 || c.WarnDays < 0 || c.WarnDays >= c.Days:
		return errors.New("请检查重试次数 (0–8) 和临期提醒天数")
	}
	_, err := c.minutes()
	return err
}

// Minute endpoints are inclusive. A repeated or overlapping window must not
// increase its probability. Evening hours get double weight.
func (c Config) minutes() ([]int, error) {
	var seen [1440]bool
	var slots []int
	for _, part := range strings.Split(c.Windows, ",") {
		a, b, _ := strings.Cut(strings.TrimSpace(part), "-")
		from, e1 := time.Parse("15:04", strings.TrimSpace(a))
		to, e2 := time.Parse("15:04", strings.TrimSpace(b))
		if e1 != nil || e2 != nil || from.After(to) {
			return nil, fmt.Errorf("无效保活时段 %q，示例 08:00-12:00,18:00-23:59", part)
		}
		for i := from.Hour()*60 + from.Minute(); i <= to.Hour()*60+to.Minute(); i++ {
			if !seen[i] {
				slots = append(slots, i)
				if i >= 18*60 {
					slots = append(slots, i)
				}
				seen[i] = true
			}
		}
	}
	return slots, nil
}

func (c Config) within(from, to time.Time) time.Time {
	slots, _ := c.minutes()
	var choices []time.Time
	for day := midnight(from); day.Before(to); day = day.AddDate(0, 0, 1) {
		for _, m := range slots {
			at := time.Date(day.Year(), day.Month(), day.Day(), m/60, m%60, 0, 0, time.Local)
			if at.Hour() != m/60 || at.Minute() != m%60 || !at.Before(to) || at.Add(time.Minute).Compare(from) <= 0 {
				continue
			}
			choices = append(choices, at)
		}
	}
	if len(choices) == 0 {
		return time.Time{}
	}
	at := choices[rand.IntN(len(choices))]
	end := at.Add(time.Minute)
	if at.Before(from) {
		at = from
	}
	if end.After(to) {
		end = to
	}
	return at.Add(time.Duration(rand.Int64N(int64(end.Sub(at))))).UTC().Truncate(time.Second)
}

func midnight(t time.Time) time.Time {
	t = t.Local()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
}

// Move a retry or a missed run into the next available viewing window.
func (c Config) allowedAfter(at time.Time) time.Time {
	at = at.UTC().Truncate(time.Second)
	slots, _ := c.minutes()
	h, m, _ := at.Local().Clock()
	closest := time.Time{}
	for i := 0; i < 3; i++ {
		day := midnight(at).AddDate(0, 0, i)
		for _, minute := range slots {
			if i == 0 && minute == h*60+m {
				return at
			}
			start := time.Date(day.Year(), day.Month(), day.Day(), minute/60, minute%60, 0, 0, time.Local)
			if start.Before(at) || start.Hour() != minute/60 || start.Minute() != minute%60 {
				continue
			}
			if closest.IsZero() || start.Before(closest) {
				closest = start
			}
		}
		if !closest.IsZero() {
			return closest.UTC().Add(time.Duration(rand.IntN(60)) * time.Second)
		}
	}
	return at
}

func (c Config) next(base, now time.Time) time.Time {
	now = now.Truncate(time.Second)
	if !base.IsZero() {
		// Use calendar days in server time. Select the day before weighting the hours.
		day := midnight(base)
		first := c.Earliest
		for first <= c.Latest && day.AddDate(0, 0, first+1).Compare(now) <= 0 {
			first++
		}
		if first <= c.Latest {
			days := rand.Perm(c.Latest - first + 1)
			for _, i := range days {
				start := day.AddDate(0, 0, first+i)
				end := start.AddDate(0, 0, 1)
				if start.Before(now) {
					start = now
				}
				if t := c.within(start, end); !t.IsZero() {
					return t
				}
			}
		}
	}
	end := now.Add(24 * time.Hour)
	if !base.IsZero() {
		if limit := base.Local().AddDate(0, 0, c.Days); limit.After(now) && limit.Before(end) {
			end = limit
		}
	}
	if t := c.within(now, end); !t.IsZero() {
		return t
	}
	return c.allowedAfter(now)
}
