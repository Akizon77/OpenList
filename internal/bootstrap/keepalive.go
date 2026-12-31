package bootstrap

import (
	"context"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/keepalive"
	"github.com/OpenListTeam/OpenList/v4/internal/notification"
	log "github.com/sirupsen/logrus"
)

var stopNotifications context.CancelFunc

func startBackgroundServices() {
	if err := db.AutoMigrate(&keepalive.EmbyKeepaliveState{}, &keepalive.EmbyKeepaliveLog{}); err != nil {
		log.Fatalf("keepalive migration: %v", err)
	}
	if err := notification.Migrate(); err != nil {
		log.Fatalf("notification migration: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopNotifications = cancel
	notification.Start(ctx)
	keepalive.Default.Start(db.GetDb(), conf.StoragesLoadSignal(), func(id uint, event, title, detail string) error {
		level := "error"
		switch event {
		case "success", "recovered":
			level = "success"
		case "expiring", "no_video":
			level = "warning"
		}
		return notification.Emit(notification.Event{Source: "emby", Event: event, StorageID: id, Level: level, Title: title, Message: detail})
	})
}
func stopBackgroundServices() {
	keepalive.Default.Stop()
	if stopNotifications != nil {
		stopNotifications()
		notification.Wait()
	}
}
