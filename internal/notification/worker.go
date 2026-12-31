package notification

import (
	"context"
	"errors"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

var (
	retryDelays = []time.Duration{
		time.Minute,
		5 * time.Minute,
		30 * time.Minute,
	}
	workerPollInterval = 5 * time.Second
	retentionInterval  = time.Hour
	deliveryBatchSize  = 20

	workerMu      sync.Mutex
	workerRunning bool
	workerCancel  context.CancelFunc
	workerWG      sync.WaitGroup
	wakeupCh      = make(chan struct{}, 1)
)

func signalWorker() {
	select {
	case wakeupCh <- struct{}{}:
	default:
	}
}

// Start launches the background notification delivery and retention worker.
// It is nonblocking and safe to call while already running (no-op).
func Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	workerMu.Lock()
	if workerRunning {
		workerMu.Unlock()
		return
	}
	wCtx, cancel := context.WithCancel(ctx)
	workerCancel = cancel
	workerRunning = true
	workerWG.Add(1)
	workerMu.Unlock()

	go func() {
		defer workerWG.Done()
		defer func() {
			workerMu.Lock()
			workerRunning = false
			workerCancel = nil
			workerMu.Unlock()
		}()
		runWorker(wCtx)
	}()
}

// Wait blocks until the background worker started by Start has stopped.
func Wait() {
	workerWG.Wait()
}

func stopWorker() {
	workerMu.Lock()
	cancel := workerCancel
	workerMu.Unlock()
	if cancel != nil {
		cancel()
	}
	workerWG.Wait()
}

func runWorker(ctx context.Context) {
	// Recover any in-flight deliveries left over from a previous crash/restart.
	if d := getDB(); d != nil {
		if err := recoverInFlight(d); err != nil {
			log.Warnf("notification: failed to recover in-flight deliveries: %v", err)
		}
		if err := pruneExpired(d); err != nil {
			log.Warnf("notification: failed initial retention prune: %v", err)
		}
		processDueDeliveries(ctx, d)
	}

	pollTicker := time.NewTicker(workerPollInterval)
	defer pollTicker.Stop()
	pruneTicker := time.NewTicker(retentionInterval)
	defer pruneTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-wakeupCh:
			if d := getDB(); d != nil {
				processDueDeliveries(ctx, d)
			}
		case <-pollTicker.C:
			if d := getDB(); d != nil {
				processDueDeliveries(ctx, d)
			}
		case <-pruneTicker.C:
			if d := getDB(); d != nil {
				if err := pruneExpired(d); err != nil {
					log.Warnf("notification: failed retention prune: %v", err)
				}
			}
		}
	}
}

func recoverInFlight(d *gorm.DB) error {
	return d.Model(&NotificationDelivery{}).
		Where("status = ? AND in_flight = ?", DeliveryPending, true).
		UpdateColumns(map[string]interface{}{
			"in_flight":     false,
			"next_retry_at": nowFunc(),
		}).Error
}

func processDueDeliveries(ctx context.Context, d *gorm.DB) int {
	if ctx.Err() != nil {
		return 0
	}
	now := nowFunc()
	var due []NotificationDelivery
	err := d.Where("status = ? AND in_flight = ? AND next_retry_at <= ?", DeliveryPending, false, now).
		Order("next_retry_at ASC, id ASC").
		Limit(deliveryBatchSize).
		Find(&due).Error
	if err != nil {
		log.Warnf("notification: failed to load due deliveries: %v", err)
		return 0
	}
	processed := 0
	for _, item := range due {
		if ctx.Err() != nil {
			break
		}
		// Atomically mark in-flight so concurrent sweeps won't duplicate work.
		claim := d.Model(&NotificationDelivery{}).
			Where("id = ? AND status = ? AND in_flight = ?", item.ID, DeliveryPending, false).
			UpdateColumn("in_flight", true)
		if claim.Error != nil || claim.RowsAffected == 0 {
			continue
		}
		deliverOne(ctx, d, item)
		processed++
	}
	return processed
}

func deliverOne(ctx context.Context, d *gorm.DB, item NotificationDelivery) {
	now := nowFunc()
	var notif Notification
	if err := d.First(&notif, item.NotificationID).Error; err != nil {
		status := DeliveryFailed
		errMsg := "notification not found"
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			errMsg = "failed to load notification"
		}
		finishDelivery(d, item.ID, map[string]interface{}{
			"status":     status,
			"in_flight":  false,
			"attempts":   item.Attempts + 1,
			"error":      errMsg,
			"updated_at": now,
		})
		return
	}

	var ch NotificationChannel
	if err := d.First(&ch, item.ChannelID).Error; err != nil {
		errMsg := "channel not found"
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			errMsg = "failed to load channel"
		}
		finishDelivery(d, item.ID, map[string]interface{}{
			"status":     DeliveryFailed,
			"in_flight":  false,
			"attempts":   item.Attempts + 1,
			"error":      errMsg,
			"updated_at": now,
		})
		return
	}

	if !ch.Enabled {
		finishDelivery(d, item.ID, map[string]interface{}{"status": DeliveryFailed, "in_flight": false, "error": "channel disabled", "updated_at": now})
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	sendErr := sendToChannel(sendCtx, &ch, &notif)
	cancel()

	doneAt := nowFunc()
	attempts := item.Attempts + 1
	if sendErr == nil {
		finishDelivery(d, item.ID, map[string]interface{}{
			"status":     DeliverySent,
			"in_flight":  false,
			"attempts":   attempts,
			"error":      "",
			"updated_at": doneAt,
		})
		return
	}

	safeErr := sanitizeError(sendErr, channelSecrets(&ch)...)
	if attempts <= len(retryDelays) {
		nextRetry := doneAt.Add(retryDelays[attempts-1])
		finishDelivery(d, item.ID, map[string]interface{}{
			"status":        DeliveryPending,
			"in_flight":     false,
			"attempts":      attempts,
			"error":         safeErr,
			"next_retry_at": nextRetry,
			"updated_at":    doneAt,
		})
		log.Warnf("notification: delivery %d (channel %d) attempt %d failed, retry scheduled: %s", item.ID, ch.ID, attempts, safeErr)
		return
	}

	finishDelivery(d, item.ID, map[string]interface{}{
		"status":     DeliveryFailed,
		"in_flight":  false,
		"attempts":   attempts,
		"error":      safeErr,
		"updated_at": doneAt,
	})
	log.Warnf("notification: delivery %d (channel %d) permanently failed after %d attempts: %s", item.ID, ch.ID, attempts, safeErr)
}

// Keep a claimed delivery from being stranded on transient database errors.
func finishDelivery(d *gorm.DB, id uint, values map[string]interface{}) {
	for attempt := 0; attempt < 3; attempt++ {
		if err := d.Model(&NotificationDelivery{}).Where("id = ?", id).UpdateColumns(values).Error; err == nil {
			return
		} else {
			log.Warnf("notification: persisting delivery %d: %v", id, err)
		}
		time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
	}
}
