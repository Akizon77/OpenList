package handles

import (
	"encoding/json"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/db"
	ka "github.com/OpenListTeam/OpenList/v4/internal/keepalive"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/server/common"
	"github.com/gin-gonic/gin"
)

func validateKeepalive(storage model.Storage) error {
	if storage.Driver != "Emby" {
		return nil
	}
	cfg := ka.DefaultConfig()
	if err := json.Unmarshal([]byte(storage.Addition), &cfg); err != nil {
		return err
	}
	return cfg.Validate()
}

func RegisterKeepalive(g *gin.RouterGroup) {
	g.GET("/list", keepaliveList)
	g.GET("/logs", keepaliveLogs)
	for _, action := range []string{"run", "cancel", "reschedule", "check"} {
		g.POST("/"+action, func(c *gin.Context) {
			var req struct {
				ID uint `json:"id" binding:"required"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				common.ErrorResp(c, err, 400)
				return
			}
			if err := ka.Default.Action(req.ID, action); err != nil {
				common.ErrorResp(c, err, 409)
				return
			}
			common.SuccessResp(c)
		})
	}
}
func keepaliveList(c *gin.Context) {
	var stores []model.Storage
	d := db.GetDb().WithContext(c.Request.Context())
	if err := d.Select("id", "mount_path", "disabled").Where("driver = ?", "Emby").Order("id").Find(&stores).Error; err != nil {
		common.ErrorResp(c, err, 500)
		return
	}
	type item struct {
		ka.Status
		ID       uint   `json:"id"`
		Mount    string `json:"mount"`
		Disabled bool   `json:"disabled"`
	}
	rows := make([]item, 0, len(stores))
	for _, st := range stores {
		rows = append(rows, item{ka.Default.Status(st.ID), st.ID, st.MountPath, st.Disabled})
	}
	now := time.Now()
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local)
	var total int64
	if err := d.Model(&ka.EmbyKeepaliveLog{}).Where("started >= ?", first.UTC()).Select("COALESCE(SUM(bytes),0)").Scan(&total).Error; err != nil {
		common.ErrorResp(c, err, 500)
		return
	}
	common.SuccessResp(c, gin.H{"content": rows, "month_bytes": total, "timezone": now.Format("MST -07:00")})
}

func keepaliveLogs(c *gin.Context) {
	var req struct {
		ID   uint `form:"id" binding:"required"`
		Page int  `form:"page" binding:"min=1,max=1000000"`
	}
	if err := c.ShouldBindQuery(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	var rows []ka.EmbyKeepaliveLog
	var total int64
	d := db.GetDb().WithContext(c.Request.Context()).Model(&ka.EmbyKeepaliveLog{}).Where("storage_id = ?", req.ID)
	if err := d.Count(&total).Error; err != nil {
		common.ErrorResp(c, err, 500)
		return
	}
	if err := d.Order("id DESC").Offset((req.Page - 1) * 20).Limit(20).Find(&rows).Error; err != nil {
		common.ErrorResp(c, err, 500)
		return
	}
	common.SuccessResp(c, gin.H{"total": total, "content": rows})
}
