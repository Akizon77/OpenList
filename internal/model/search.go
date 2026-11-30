package model

import (
	"fmt"
	"time"
)

const (
	IndexStatusIdle     = "idle"
	IndexStatusScanning = "scanning"
	IndexStatusWriting  = "writing"
	IndexStatusDone     = "done"
	IndexStatusPartial  = "partial"
	IndexStatusFailed   = "failed"
	IndexStatusStopped  = "stopped"
	IndexStatusPending  = "pending"
	IndexStatusSkipped  = "skipped"
)

type StorageIndexStatus struct {
	MountPath    string     `json:"mount_path"`
	Driver       string     `json:"driver,omitempty"`
	Status       string     `json:"status"`
	SkipReason   string     `json:"skip_reason,omitempty"`
	NativeSearch bool       `json:"native_search,omitempty"`
	ObjCount     uint64     `json:"obj_count"`
	ScannedCount uint64     `json:"scanned_count,omitempty"`
	ScannedDirs  uint64     `json:"scanned_dirs,omitempty"`
	ErrorCount   int        `json:"error_count,omitempty"`
	Error        string     `json:"error,omitempty"`
	UpdatedAt    *time.Time `json:"updated_at,omitempty"`
	LastAttempt  *time.Time `json:"last_attempt,omitempty"`
}

type IndexErrorItem struct {
	Storage string    `json:"storage,omitempty"`
	Path    string    `json:"path"`
	Error   string    `json:"error"`
	Time    time.Time `json:"time"`
}

type IndexProgress struct {
	ObjCount        uint64               `json:"obj_count"`
	ScannedCount    uint64               `json:"scanned_count"`
	ScannedDirs     uint64               `json:"scanned_dirs,omitempty"`
	WrittenCount    uint64               `json:"written_count,omitempty"`
	WriteTotal      uint64               `json:"write_total,omitempty"`
	IsDone          bool                 `json:"is_done"`
	Status          string               `json:"status,omitempty"`
	Mode            string               `json:"mode,omitempty"`
	SupportsUpdate  bool                 `json:"supports_update"`
	StartedAt       *time.Time           `json:"started_at,omitempty"`
	UpdatedAt       *time.Time           `json:"updated_at,omitempty"`
	LastDoneTime    *time.Time           `json:"last_done_time"`
	LastAttemptTime *time.Time           `json:"last_attempt_time"`
	CurrentStorage  string               `json:"current_storage,omitempty"`
	CurrentPath     string               `json:"current_path,omitempty"`
	TotalStorages   int                  `json:"total_storages,omitempty"`
	DoneStorages    int                  `json:"done_storages,omitempty"`
	FailedStorages  int                  `json:"failed_storages,omitempty"`
	ErrorCount      int                  `json:"error_count,omitempty"`
	Error           string               `json:"error"`
	Storages        []StorageIndexStatus `json:"storages,omitempty"`
	Errors          []IndexErrorItem     `json:"errors,omitempty"`
}

type SearchReq struct {
	Parent   string `json:"parent"`
	Keywords string `json:"keywords"`
	// 0 for all, 1 for dir, 2 for file
	Scope int `json:"scope"`
	PageReq
}

type SearchNode struct {
	Parent string `json:"parent" gorm:"index"`
	Name   string `json:"name"`
	IsDir  bool   `json:"is_dir"`
	Size   int64  `json:"size"`
}

func (p *SearchReq) Validate() error {
	if p.Page < 1 {
		return fmt.Errorf("page can't < 1")
	}
	if p.PerPage < 1 {
		return fmt.Errorf("per_page can't < 1")
	}
	return nil
}

func (s *SearchNode) Type() string {
	return "SearchNode"
}
