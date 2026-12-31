package handles

import (
	"errors"
	"net/http"
	"path"

	"github.com/OpenListTeam/OpenList/v4/drivers/emby"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/server/common"
	"github.com/gin-gonic/gin"
)

// FsHideEmbyResume never dispatches to generic file deletion, even if a mount
// was replaced between opening the confirmation dialog and submitting it.
func FsHideEmbyResume(c *gin.Context) {
	var req struct {
		Dir      string   `json:"dir" binding:"required"`
		Names    []string `json:"names" binding:"required,min=1"`
		Password string   `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ErrorResp(c, err, http.StatusBadRequest)
		return
	}
	user := c.Request.Context().Value(conf.UserKey).(*model.User)
	dir, err := user.JoinPath(req.Dir)
	if err != nil || !user.CanRemove() {
		common.ErrorResp(c, errs.PermissionDenied, http.StatusForbidden)
		return
	}
	storage, actualDir, err := op.GetStorageAndActualPath(dir)
	d, ok := storage.(*emby.Emby)
	if err != nil || !ok || actualDir != emby.ResumePath {
		common.ErrorResp(c, errs.PermissionDenied, http.StatusForbidden)
		return
	}
	meta, err := op.GetNearestMeta(dir)
	if err != nil && !errors.Is(err, errs.MetaNotFound) {
		common.ErrorResp(c, err, http.StatusInternalServerError)
		return
	}
	if !common.CanAccess(user, meta, dir, req.Password) || !common.CanWrite(user, meta, dir) {
		common.ErrorResp(c, errs.PermissionDenied, http.StatusForbidden)
		return
	}

	// Resolve names on the server and validate the entire selection before writing.
	ctx := c.Request.Context()
	entries := make([]model.Obj, 0, len(req.Names))
	seen := make(map[string]bool)
	for _, name := range req.Names {
		if seen[name] {
			continue
		}
		seen[name] = true
		if checkRelativePath(name) != nil || !common.CanAccess(user, meta, path.Join(dir, name), req.Password) {
			common.ErrorResp(c, errs.PermissionDenied, http.StatusForbidden)
			return
		}
		entry, err := op.GetUnwrap(ctx, d, path.Join(actualDir, name))
		if err != nil || !emby.IsResumeEntry(entry) {
			common.ErrorStrResp(c, "Invalid Continue Watching entry", http.StatusConflict)
			return
		}
		entries = append(entries, entry)
	}
	for _, entry := range entries {
		if err := d.Remove(ctx, entry); err != nil {
			common.ErrorResp(c, err, http.StatusBadGateway)
			return
		}
	}
	common.SuccessResp(c)
}
