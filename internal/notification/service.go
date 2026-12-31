package notification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// nowFunc is overridden only in package tests.
var nowFunc = func() time.Time {
	return time.Now().UTC()
}

func seedDefaultRules(d *gorm.DB) error {
	now := nowFunc()
	for _, ev := range OrderedEvents {
		def := defaultRuleForEvent(ev)
		row := NotificationRule{
			Event:          def.Event,
			Inbox:          def.Inbox,
			Push:           def.Push,
			ChannelIDsJSON: "[]",
			IntervalHours:  def.IntervalHours,
			UpdatedAt:      now,
		}
		if err := d.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
			return err
		}
	}
	return nil
}

func encodeChannelIDs(ids []uint) string {
	clean := dedupeUintIDs(ids)
	b, _ := json.Marshal(clean)
	return string(b)
}

func decodeChannelIDs(raw string) []uint {
	if strings.TrimSpace(raw) == "" {
		return []uint{}
	}
	var ids []uint
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return []uint{}
	}
	return dedupeUintIDs(ids)
}

func dedupeUintIDs(ids []uint) []uint {
	if len(ids) == 0 {
		return []uint{}
	}
	seen := make(map[uint]struct{}, len(ids))
	out := make([]uint, 0, len(ids))
	for _, id := range ids {
		if id == 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func loadRule(d *gorm.DB, ev string) (RuleDTO, error) {
	var row NotificationRule
	err := d.Where("event = ?", ev).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return defaultRuleForEvent(ev), nil
	}
	if err != nil {
		return RuleDTO{}, err
	}
	interval := row.IntervalHours
	if interval <= 0 {
		interval = DefaultIntervalHours
	}
	return RuleDTO{
		Event:         row.Event,
		Inbox:         row.Inbox,
		Push:          row.Push,
		ChannelIDs:    decodeChannelIDs(row.ChannelIDsJSON),
		IntervalHours: interval,
	}, nil
}

func listRules(d *gorm.DB) ([]RuleDTO, error) {
	var rows []NotificationRule
	if err := d.Find(&rows).Error; err != nil {
		return nil, err
	}
	byEvent := make(map[string]NotificationRule, len(rows))
	for _, r := range rows {
		byEvent[r.Event] = r
	}
	out := make([]RuleDTO, 0, len(OrderedEvents))
	for _, ev := range OrderedEvents {
		r, ok := byEvent[ev]
		if !ok {
			out = append(out, defaultRuleForEvent(ev))
			continue
		}
		interval := r.IntervalHours
		if interval <= 0 {
			interval = DefaultIntervalHours
		}
		out = append(out, RuleDTO{
			Event:         ev,
			Inbox:         r.Inbox,
			Push:          r.Push,
			ChannelIDs:    decodeChannelIDs(r.ChannelIDsJSON),
			IntervalHours: interval,
		})
	}
	return out, nil
}

func saveRules(d *gorm.DB, rules []RuleDTO) ([]RuleDTO, error) {
	now := nowFunc()
	err := d.Transaction(func(tx *gorm.DB) error {
		for _, r := range rules {
			ev := strings.TrimSpace(r.Event)
			if !isKnownEvent(ev) {
				return fmt.Errorf("%w: unknown event %q", ErrInvalid, ev)
			}
			if r.IntervalHours < 0 || r.IntervalHours > 24*365 {
				return fmt.Errorf("%w: invalid interval_hours for event %q", ErrInvalid, ev)
			}
			interval := r.IntervalHours
			if interval == 0 {
				interval = DefaultIntervalHours
			}
			row := NotificationRule{
				Event:          ev,
				Inbox:          r.Inbox,
				Push:           r.Push,
				ChannelIDsJSON: encodeChannelIDs(r.ChannelIDs),
				IntervalHours:  interval,
				UpdatedAt:      now,
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "event"}},
				DoUpdates: clause.AssignmentColumns([]string{"inbox", "push", "channel_ids", "interval_hours", "updated_at"}),
			}).Create(&row).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return listRules(d)
}

// Emit persists a notification event according to the configured rule,
// applying coalescing (same source/storage/event within interval_hours,
// except severity upgrades or reopen after recovered), and queues async
// delivery outbox entries when push is enabled.
func Emit(e Event) error {
	d := getDB()
	if d == nil {
		return ErrDBNotReady
	}
	ev := strings.TrimSpace(e.Event)
	if !isKnownEvent(ev) {
		return fmt.Errorf("%w: unknown event %q", ErrInvalid, ev)
	}
	source := strings.TrimSpace(e.Source)
	if source == "" {
		source = SourceEmby
	}
	source = truncateRunes(source, maxSourceLen)
	level := normalizeLevel(e.Level, ev)
	title := truncateRunes(strings.TrimSpace(e.Title), maxTitleLen)
	if title == "" {
		title = ev
	}
	message := truncateRunes(strings.TrimSpace(e.Message), maxMessageLen)

	now := nowFunc()
	enqueued := false

	err := d.Transaction(func(tx *gorm.DB) error {
		rule, err := loadRule(tx, ev)
		if err != nil {
			return err
		}
		if !rule.Inbox && !rule.Push {
			return nil
		}

		interval := time.Duration(rule.IntervalHours) * time.Hour
		if interval <= 0 {
			interval = DefaultIntervalHours * time.Hour
		}

		// Find most recent notification for (source, storage_id, event).
		var prev Notification
		hasPrev := false
		err = tx.Where("source = ? AND storage_id = ? AND event = ?", source, e.StorageID, ev).
			Order("updated_at DESC, id DESC").
			First(&prev).Error
		if err == nil {
			hasPrev = true
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		coalesce := false
		if hasPrev && now.Sub(prev.CreatedAt) < interval {
			severityUpgrade := severityRank(level) > severityRank(prev.Level)
			reopened := false
			if ev != EventRecovered {
				var recCount int64
				if err := tx.Model(&Notification{}).
					Where("source = ? AND storage_id = ? AND event = ? AND (id > ? OR updated_at > ?)",
						source, e.StorageID, EventRecovered, prev.ID, prev.UpdatedAt).
					Count(&recCount).Error; err != nil {
					return err
				}
				reopened = recCount > 0
			}
			if !severityUpgrade && !reopened {
				coalesce = true
			}
		}

		if coalesce {
			updates := map[string]interface{}{
				"count":      prev.Count + 1,
				"title":      title,
				"message":    message,
				"level":      level,
				"updated_at": now,
			}
			if rule.Inbox && prev.Hidden {
				updates["hidden"] = false
			}
			return tx.Model(&Notification{}).Where("id = ?", prev.ID).UpdateColumns(updates).Error
		}

		notif := Notification{
			Source:    source,
			Event:     ev,
			Level:     level,
			Title:     title,
			Message:   message,
			StorageID: e.StorageID,
			Count:     1,
			Read:      false,
			Hidden:    !rule.Inbox,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := tx.Create(&notif).Error; err != nil {
			return err
		}

		if !rule.Push {
			return nil
		}

		q := tx.Where("enabled = ?", true)
		if len(rule.ChannelIDs) > 0 {
			q = q.Where("id IN ?", rule.ChannelIDs)
		}
		var channels []NotificationChannel
		if err := q.Order("id ASC").Find(&channels).Error; err != nil {
			return err
		}
		for _, ch := range channels {
			delivery := NotificationDelivery{
				NotificationID: notif.ID,
				ChannelID:      ch.ID,
				Status:         DeliveryPending,
				Attempts:       0,
				Error:          "",
				NextRetryAt:    now,
				InFlight:       false,
				CreatedAt:      now,
				UpdatedAt:      now,
			}
			if err := tx.Create(&delivery).Error; err != nil {
				return err
			}
			enqueued = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if enqueued {
		signalWorker()
	}
	return nil
}

type listNotificationParams struct {
	Page       int
	PerPage    int
	Level      string
	UnreadOnly bool
	Source     string
}

type listNotificationResult struct {
	Content []NotificationDTO `json:"content"`
	Total   int64             `json:"total"`
	Unread  int64             `json:"unread"`
}

func listNotifications(d *gorm.DB, p listNotificationParams) (listNotificationResult, error) {
	if p.Page < 1 {
		p.Page = 1
	}
	if p.PerPage < 1 {
		p.PerPage = 20
	}
	if p.PerPage > 100 {
		p.PerPage = 100
	}

	var unread int64
	if err := d.Model(&Notification{}).Where(map[string]any{"hidden": false, "read": false}).Count(&unread).Error; err != nil {
		return listNotificationResult{}, err
	}

	q := d.Model(&Notification{}).Where("hidden = ?", false)
	if p.Level != "" {
		q = q.Where("level = ?", p.Level)
	}
	if p.UnreadOnly {
		q = q.Where(map[string]any{"read": false})
	}
	if p.Source != "" {
		q = q.Where("source = ?", p.Source)
	}

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return listNotificationResult{}, err
	}

	var rows []Notification
	offset := (p.Page - 1) * p.PerPage
	if err := q.Order("updated_at DESC, id DESC").Offset(offset).Limit(p.PerPage).Find(&rows).Error; err != nil {
		return listNotificationResult{}, err
	}

	content := make([]NotificationDTO, 0, len(rows))
	for _, r := range rows {
		content = append(content, toNotificationDTO(r))
	}
	return listNotificationResult{
		Content: content,
		Total:   total,
		Unread:  unread,
	}, nil
}

func countUnread(d *gorm.DB) (int64, error) {
	var unread int64
	err := d.Model(&Notification{}).Where(map[string]any{"hidden": false, "read": false}).Count(&unread).Error
	return unread, err
}

func markRead(d *gorm.DB, id uint) error {
	if id == 0 {
		return d.Model(&Notification{}).Where(map[string]any{"hidden": false, "read": false}).UpdateColumn("read", true).Error
	}
	var existing Notification
	if err := d.Where("id = ? AND hidden = ?", id, false).First(&existing).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	if existing.Read {
		return nil
	}
	return d.Model(&Notification{}).Where("id = ?", id).UpdateColumn("read", true).Error
}

func deleteNotification(d *gorm.DB, id uint) error {
	if id == 0 {
		return fmt.Errorf("%w: id is required", ErrInvalid)
	}
	return d.Transaction(func(tx *gorm.DB) error {
		res := tx.Where("id = ?", id).Delete(&Notification{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		return tx.Where("notification_id = ?", id).Delete(&NotificationDelivery{}).Error
	})
}

func listChannels(d *gorm.DB) ([]ChannelDTO, error) {
	var rows []NotificationChannel
	if err := d.Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]ChannelDTO, 0, len(rows))
	for _, r := range rows {
		out = append(out, toRedactedChannelDTO(r))
	}
	return out, nil
}

func saveChannel(d *gorm.DB, in ChannelDTO) (ChannelDTO, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len([]rune(name)) > maxNameLen {
		return ChannelDTO{}, fmt.Errorf("%w: channel name is required (max %d chars)", ErrInvalid, maxNameLen)
	}
	chType := strings.ToLower(strings.TrimSpace(in.Type))
	if chType != ChannelTelegram && chType != ChannelWebhook {
		return ChannelDTO{}, fmt.Errorf("%w: channel type must be telegram or webhook", ErrInvalid)
	}

	now := nowFunc()
	var row NotificationChannel
	if in.ID > 0 {
		if err := d.First(&row, in.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ChannelDTO{}, ErrNotFound
			}
			return ChannelDTO{}, err
		}
		// Blank secret fields preserve prior values.
		botToken := strings.TrimSpace(in.BotToken)
		if botToken == "" {
			botToken = row.BotToken
		}
		webhookURL := strings.TrimSpace(in.URL)
		if webhookURL == "" {
			webhookURL = row.URL
		}
		headers := strings.TrimSpace(in.Headers)
		if headers == "" {
			headers = row.Headers
		}
		row.Name = name
		row.Type = chType
		row.Enabled = in.Enabled
		row.BotToken = botToken
		row.ChatID = strings.TrimSpace(in.ChatID)
		row.TopicID = strings.TrimSpace(in.TopicID)
		row.URL = webhookURL
		row.Headers = headers
		row.Template = in.Template
		row.UpdatedAt = now
	} else {
		row = NotificationChannel{
			Name:      name,
			Type:      chType,
			Enabled:   in.Enabled,
			BotToken:  strings.TrimSpace(in.BotToken),
			ChatID:    strings.TrimSpace(in.ChatID),
			TopicID:   strings.TrimSpace(in.TopicID),
			URL:       strings.TrimSpace(in.URL),
			Headers:   strings.TrimSpace(in.Headers),
			Template:  in.Template,
			CreatedAt: now,
			UpdatedAt: now,
		}
	}

	if err := validateChannel(&row); err != nil {
		return ChannelDTO{}, err
	}

	if row.ID > 0 {
		if err := d.Save(&row).Error; err != nil {
			return ChannelDTO{}, err
		}
	} else {
		if err := d.Create(&row).Error; err != nil {
			return ChannelDTO{}, err
		}
	}
	return toRedactedChannelDTO(row), nil
}

func validateChannel(ch *NotificationChannel) error {
	switch ch.Type {
	case ChannelTelegram:
		if ch.BotToken == "" {
			return fmt.Errorf("%w: bot_token is required", ErrInvalid)
		}
		if ch.ChatID == "" {
			return fmt.Errorf("%w: chat_id is required", ErrInvalid)
		}
		if ch.TopicID != "" {
			tid, err := strconv.ParseInt(ch.TopicID, 10, 64)
			if err != nil || tid <= 0 {
				return fmt.Errorf("%w: topic_id must be a positive integer", ErrInvalid)
			}
		}
	case ChannelWebhook:
		if ch.URL == "" {
			return fmt.Errorf("%w: url is required", ErrInvalid)
		}
		if len(ch.URL) > maxURLLen {
			return fmt.Errorf("%w: url exceeds max length", ErrInvalid)
		}
		if err := validateWebhookURL(ch.URL); err != nil {
			return fmt.Errorf("%w: %s", ErrInvalid, sanitizeError(err, channelSecrets(ch)...))
		}
		if len(ch.Headers) > maxHeadersLen {
			return fmt.Errorf("%w: headers exceed max length", ErrInvalid)
		}
		if ch.Headers != "" {
			if _, err := parseHeaders(ch.Headers); err != nil {
				return fmt.Errorf("%w: %s", ErrInvalid, sanitizeError(err, channelSecrets(ch)...))
			}
		}
		if len(ch.Template) > maxTplLen {
			return fmt.Errorf("%w: template exceeds max length", ErrInvalid)
		}
		if strings.TrimSpace(ch.Template) != "" {
			sample := Notification{
				Source:    SourceEmby,
				Event:     EventFailed,
				Level:     LevelError,
				Title:     "sample \"title\"",
				Message:   "line1\nline2",
				StorageID: 1,
			}
			if _, err := renderWebhookTemplate(ch.Template, sample); err != nil {
				return fmt.Errorf("%w: invalid template JSON", ErrInvalid)
			}
		}
	default:
		return fmt.Errorf("%w: unsupported channel type", ErrInvalid)
	}
	return nil
}

func deleteChannel(d *gorm.DB, id uint) error {
	if id == 0 {
		return fmt.Errorf("%w: id is required", ErrInvalid)
	}
	return d.Transaction(func(tx *gorm.DB) error {
		res := tx.Where("id = ?", id).Delete(&NotificationChannel{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		return tx.Where("channel_id = ? AND status = ?", id, DeliveryPending).Delete(&NotificationDelivery{}).Error
	})
}

func testChannel(ctx context.Context, d *gorm.DB, id uint) error {
	if id == 0 {
		return fmt.Errorf("%w: id is required", ErrInvalid)
	}
	var ch NotificationChannel
	if err := d.First(&ch, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	sample := Notification{
		Source:    SourceEmby,
		Event:     "test",
		Level:     LevelInfo,
		Title:     "Test Notification",
		Message:   "This is a test notification from OpenList.",
		StorageID: 0,
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := sendToChannel(sendCtx, &ch, &sample); err != nil {
		return errors.New(sanitizeError(err, channelSecrets(&ch)...))
	}
	return nil
}

type listDeliveryResult struct {
	Content []DeliveryDTO `json:"content"`
	Total   int64         `json:"total"`
}

func listDeliveries(d *gorm.DB, page, perPage int) (listDeliveryResult, error) {
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 20
	}
	if perPage > 100 {
		perPage = 100
	}
	var total int64
	if err := d.Model(&NotificationDelivery{}).Count(&total).Error; err != nil {
		return listDeliveryResult{}, err
	}
	var rows []NotificationDelivery
	offset := (page - 1) * perPage
	if err := d.Order("updated_at DESC, id DESC").Offset(offset).Limit(perPage).Find(&rows).Error; err != nil {
		return listDeliveryResult{}, err
	}
	content := make([]DeliveryDTO, 0, len(rows))
	for _, r := range rows {
		content = append(content, toDeliveryDTO(r))
	}
	return listDeliveryResult{
		Content: content,
		Total:   total,
	}, nil
}

func retryDelivery(d *gorm.DB, id uint) error {
	if id == 0 {
		return fmt.Errorf("%w: id is required", ErrInvalid)
	}
	var row NotificationDelivery
	if err := d.First(&row, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	if row.Status == DeliverySent {
		return fmt.Errorf("%w: delivery already sent", ErrInvalid)
	}
	now := nowFunc()
	res := d.Model(&NotificationDelivery{}).Where("id = ? AND status <> ? AND in_flight = ?", id, DeliverySent, false).UpdateColumns(map[string]interface{}{
		"status":        DeliveryPending,
		"attempts":      0,
		"error":         "",
		"next_retry_at": now,
		"in_flight":     false,
		"updated_at":    now,
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: delivery already sent or in progress", ErrInvalid)
	}
	signalWorker()
	return nil
}

func pruneExpired(d *gorm.DB) error {
	cutoff := nowFunc().Add(-DefaultRetention)
	return d.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("updated_at < ?", cutoff).Delete(&NotificationDelivery{}).Error; err != nil {
			return err
		}
		if err := tx.Where("updated_at < ?", cutoff).Delete(&Notification{}).Error; err != nil {
			return err
		}
		return nil
	})
}
