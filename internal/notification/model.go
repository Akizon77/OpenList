package notification

import (
	"errors"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"gorm.io/gorm"
)

const (
	SourceEmby = "emby"

	EventSuccess   = "success"
	EventFailed    = "failed"
	EventExpiring  = "expiring"
	EventExpired   = "expired"
	EventAuth      = "auth"
	EventFFmpeg    = "ffmpeg"
	EventNoVideo   = "no_video"
	EventRecovered = "recovered"

	LevelInfo    = "info"
	LevelWarning = "warning"
	LevelError   = "error"
	LevelSuccess = "success"

	ChannelTelegram = "telegram"
	ChannelWebhook  = "webhook"

	DeliveryPending = "pending"
	DeliverySent    = "sent"
	DeliveryFailed  = "failed"

	DefaultIntervalHours = 24
	DefaultRetention     = 90 * 24 * time.Hour

	maxSourceLen  = 64
	maxEventLen   = 64
	maxTitleLen   = 256
	maxMessageLen = 4000
	maxNameLen    = 128
	maxErrorLen   = 500
	maxURLLen     = 2048
	maxHeadersLen = 8192
	maxTplLen     = 16384
)

var (
	// OrderedEvents defines the exact supported rule events in deterministic order.
	OrderedEvents = []string{
		EventSuccess,
		EventFailed,
		EventExpiring,
		EventExpired,
		EventAuth,
		EventFFmpeg,
		EventNoVideo,
		EventRecovered,
	}

	knownEventSet = func() map[string]struct{} {
		m := make(map[string]struct{}, len(OrderedEvents))
		for _, ev := range OrderedEvents {
			m[ev] = struct{}{}
		}
		return m
	}()

	ErrDBNotReady = errors.New("notification database is not initialized")
	ErrNotFound   = errors.New("record not found")
	ErrInvalid    = errors.New("invalid input")
)

// Event represents a notification event emitted by backend subsystems.
type Event struct {
	Source    string
	Event     string
	Level     string
	Title     string
	Message   string
	StorageID uint
}

// Notification is the durable inbox model.
type Notification struct {
	ID        uint      `gorm:"primaryKey"`
	Source    string    `gorm:"size:64;not null;index:idx_notif_lookup,priority:1;index:idx_notif_source"`
	Event     string    `gorm:"size:64;not null;index:idx_notif_lookup,priority:3;index:idx_notif_event"`
	Level     string    `gorm:"size:32;not null;index"`
	Title     string    `gorm:"size:256;not null"`
	Message   string    `gorm:"type:text"`
	StorageID uint      `gorm:"not null;default:0;index:idx_notif_lookup,priority:2"`
	Count     int       `gorm:"not null;default:1"`
	Read      bool      `gorm:"not null;default:false;index"`
	Hidden    bool      `gorm:"not null;default:false;index"`
	CreatedAt time.Time `gorm:"index"`
	UpdatedAt time.Time `gorm:"index"`
}

// NotificationChannel stores a configured push destination (telegram or webhook).
type NotificationChannel struct {
	ID        uint      `gorm:"primaryKey"`
	Name      string    `gorm:"size:128;not null"`
	Type      string    `gorm:"size:32;not null"`
	Enabled   bool      `gorm:"not null;default:false"`
	BotToken  string    `gorm:"type:text"`
	ChatID    string    `gorm:"size:128"`
	TopicID   string    `gorm:"size:64"`
	URL       string    `gorm:"type:text"`
	Headers   string    `gorm:"type:text"`
	Template  string    `gorm:"type:text"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

// NotificationRule stores routing and coalescing configuration per event.
type NotificationRule struct {
	Event          string `gorm:"primaryKey;size:64"`
	Inbox          bool   `gorm:"not null"`
	Push           bool   `gorm:"not null"`
	ChannelIDsJSON string `gorm:"column:channel_ids;type:text"`
	IntervalHours  int    `gorm:"not null;default:24"`
	UpdatedAt      time.Time
}

// NotificationDelivery is the durable outbox entry for async delivery.
type NotificationDelivery struct {
	ID             uint      `gorm:"primaryKey"`
	NotificationID uint      `gorm:"not null;index"`
	ChannelID      uint      `gorm:"not null;index"`
	Status         string    `gorm:"size:32;not null;index:idx_delivery_due,priority:1"`
	Attempts       int       `gorm:"not null;default:0"`
	Error          string    `gorm:"type:text"`
	NextRetryAt    time.Time `gorm:"index:idx_delivery_due,priority:2"`
	InFlight       bool      `gorm:"not null;default:false;index"`
	CreatedAt      time.Time
	UpdatedAt      time.Time `gorm:"index"`
}

// NotificationDTO is the API representation of a notification.
type NotificationDTO struct {
	ID        uint   `json:"id"`
	Source    string `json:"source"`
	Event     string `json:"event"`
	Level     string `json:"level"`
	Title     string `json:"title"`
	Message   string `json:"message"`
	StorageID uint   `json:"storage_id"`
	Count     int    `json:"count"`
	Read      bool   `json:"read"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// ChannelDTO is the API representation of a channel.
// Secret fields (bot_token, headers, url) are redacted to "" in responses.
type ChannelDTO struct {
	ID       uint   `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Enabled  bool   `json:"enabled"`
	BotToken string `json:"bot_token"`
	ChatID   string `json:"chat_id"`
	TopicID  string `json:"topic_id"`
	URL      string `json:"url"`
	Headers  string `json:"headers"`
	Template string `json:"template"`
}

// RuleDTO is the API representation of a rule.
type RuleDTO struct {
	Event         string `json:"event"`
	Inbox         bool   `json:"inbox"`
	Push          bool   `json:"push"`
	ChannelIDs    []uint `json:"channel_ids"`
	IntervalHours int    `json:"interval_hours"`
}

// DeliveryDTO is the API representation of a delivery outbox item.
type DeliveryDTO struct {
	ID             uint   `json:"id"`
	NotificationID uint   `json:"notification_id"`
	ChannelID      uint   `json:"channel_id"`
	Status         string `json:"status"`
	Attempts       int    `json:"attempts"`
	Error          string `json:"error"`
	UpdatedAt      string `json:"updated_at"`
}

// Models returns all GORM models owned by the notification package.
func Models() []interface{} {
	return []interface{}{
		new(Notification),
		new(NotificationChannel),
		new(NotificationRule),
		new(NotificationDelivery),
	}
}

// Migrate runs GORM AutoMigrate for notification models and seeds missing default rules.
func Migrate() error {
	d := getDB()
	if d == nil {
		return ErrDBNotReady
	}
	var err error
	if conf.Conf != nil && conf.Conf.Database.Type == "mysql" {
		err = d.Set("gorm:table_options", "ENGINE=InnoDB CHARSET=utf8mb4").AutoMigrate(Models()...)
	} else {
		err = d.AutoMigrate(Models()...)
	}
	if err != nil {
		return err
	}
	return seedDefaultRules(d)
}

func getDB() *gorm.DB {
	return db.GetDb()
}

func isKnownEvent(ev string) bool {
	_, ok := knownEventSet[ev]
	return ok
}

func defaultRuleForEvent(ev string) RuleDTO {
	on := ev != EventSuccess
	return RuleDTO{
		Event:         ev,
		Inbox:         on,
		Push:          on,
		ChannelIDs:    []uint{},
		IntervalHours: DefaultIntervalHours,
	}
}

func defaultLevelForEvent(ev string) string {
	switch ev {
	case EventSuccess, EventRecovered:
		return LevelSuccess
	case EventExpiring, EventNoVideo:
		return LevelWarning
	case EventFailed, EventExpired, EventAuth, EventFFmpeg:
		return LevelError
	default:
		return LevelInfo
	}
}

func normalizeLevel(level, ev string) string {
	l := strings.ToLower(strings.TrimSpace(level))
	switch l {
	case LevelInfo, LevelWarning, LevelError, LevelSuccess:
		return l
	case "warn":
		return LevelWarning
	default:
		return defaultLevelForEvent(ev)
	}
}

func severityRank(level string) int {
	switch level {
	case LevelError:
		return 3
	case LevelWarning:
		return 2
	case LevelInfo:
		return 1
	case LevelSuccess:
		return 0
	default:
		return 1
	}
}

func truncateRunes(s string, max int) string {
	if max <= 0 || s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func toNotificationDTO(n Notification) NotificationDTO {
	return NotificationDTO{
		ID:        n.ID,
		Source:    n.Source,
		Event:     n.Event,
		Level:     n.Level,
		Title:     n.Title,
		Message:   n.Message,
		StorageID: n.StorageID,
		Count:     n.Count,
		Read:      n.Read,
		CreatedAt: n.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt: n.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

func toRedactedChannelDTO(c NotificationChannel) ChannelDTO {
	return ChannelDTO{
		ID:       c.ID,
		Name:     c.Name,
		Type:     c.Type,
		Enabled:  c.Enabled,
		BotToken: "",
		ChatID:   c.ChatID,
		TopicID:  c.TopicID,
		URL:      "",
		Headers:  "",
		Template: c.Template,
	}
}

func toDeliveryDTO(d NotificationDelivery) DeliveryDTO {
	return DeliveryDTO{
		ID:             d.ID,
		NotificationID: d.NotificationID,
		ChannelID:      d.ChannelID,
		Status:         d.Status,
		Attempts:       d.Attempts,
		Error:          d.Error,
		UpdatedAt:      d.UpdatedAt.UTC().Format(time.RFC3339),
	}
}
