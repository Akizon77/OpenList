package notification

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

type apiResp struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data"`
}

func okResp(c *gin.Context, data interface{}) {
	c.JSON(http.StatusOK, apiResp{
		Code:    http.StatusOK,
		Message: "success",
		Data:    data,
	})
}

func errResp(c *gin.Context, code int, msg string) {
	c.JSON(http.StatusOK, apiResp{
		Code:    code,
		Message: msg,
		Data:    nil,
	})
}

func writeServiceErr(c *gin.Context, err error) {
	switch {
	case errors.Is(err, ErrInvalid):
		errResp(c, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrNotFound):
		errResp(c, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrDBNotReady):
		errResp(c, http.StatusInternalServerError, err.Error())
	default:
		errResp(c, http.StatusInternalServerError, "internal error")
	}
}

type idReq struct {
	ID uint `json:"id"`
}

type saveRulesReq struct {
	Rules []RuleDTO `json:"rules"`
}

// Register mounts all notification center routes onto the provided admin RouterGroup.
// Caller mounts this at /api/admin/notification (frontend uses /admin/notification).
func Register(g *gin.RouterGroup) {
	g.GET("/list", handleList)
	g.GET("/unread", handleUnread)
	g.POST("/read", handleRead)
	g.POST("/delete", handleDelete)

	g.GET("/channel/list", handleChannelList)
	g.POST("/channel/save", handleChannelSave)
	g.POST("/channel/delete", handleChannelDelete)
	g.POST("/channel/test", handleChannelTest)

	g.GET("/rule/list", handleRuleList)
	g.POST("/rule/save", handleRuleSave)

	g.GET("/delivery/list", handleDeliveryList)
	g.POST("/delivery/retry", handleDeliveryRetry)
}

func parsePageQuery(c *gin.Context) (page, perPage int) {
	page, _ = strconv.Atoi(c.DefaultQuery("page", "1"))
	perPage, _ = strconv.Atoi(c.DefaultQuery("per_page", "20"))
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 20
	}
	if perPage > 100 {
		perPage = 100
	}
	return page, perPage
}

func handleList(c *gin.Context) {
	d := getDB()
	if d == nil {
		writeServiceErr(c, ErrDBNotReady)
		return
	}
	page, perPage := parsePageQuery(c)
	unreadStr := strings.ToLower(strings.TrimSpace(c.DefaultQuery("unread", "false")))
	unreadOnly := unreadStr == "true" || unreadStr == "1"

	res, err := listNotifications(d, listNotificationParams{
		Page:       page,
		PerPage:    perPage,
		Level:      strings.ToLower(strings.TrimSpace(c.Query("level"))),
		UnreadOnly: unreadOnly,
		Source:     strings.TrimSpace(c.Query("source")),
	})
	if err != nil {
		writeServiceErr(c, err)
		return
	}
	okResp(c, res)
}

func handleUnread(c *gin.Context) {
	d := getDB()
	if d == nil {
		writeServiceErr(c, ErrDBNotReady)
		return
	}
	unread, err := countUnread(d)
	if err != nil {
		writeServiceErr(c, err)
		return
	}
	okResp(c, gin.H{"unread": unread})
}

func handleRead(c *gin.Context) {
	d := getDB()
	if d == nil {
		writeServiceErr(c, ErrDBNotReady)
		return
	}
	var req idReq
	if err := c.ShouldBindJSON(&req); err != nil {
		errResp(c, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := markRead(d, req.ID); err != nil {
		writeServiceErr(c, err)
		return
	}
	okResp(c, nil)
}

func handleDelete(c *gin.Context) {
	d := getDB()
	if d == nil {
		writeServiceErr(c, ErrDBNotReady)
		return
	}
	var req idReq
	if err := c.ShouldBindJSON(&req); err != nil {
		errResp(c, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := deleteNotification(d, req.ID); err != nil {
		writeServiceErr(c, err)
		return
	}
	okResp(c, nil)
}

func handleChannelList(c *gin.Context) {
	d := getDB()
	if d == nil {
		writeServiceErr(c, ErrDBNotReady)
		return
	}
	channels, err := listChannels(d)
	if err != nil {
		writeServiceErr(c, err)
		return
	}
	okResp(c, channels)
}

func handleChannelSave(c *gin.Context) {
	d := getDB()
	if d == nil {
		writeServiceErr(c, ErrDBNotReady)
		return
	}
	var req ChannelDTO
	if err := c.ShouldBindJSON(&req); err != nil {
		errResp(c, http.StatusBadRequest, "invalid request body")
		return
	}
	saved, err := saveChannel(d, req)
	if err != nil {
		writeServiceErr(c, err)
		return
	}
	okResp(c, saved)
}

func handleChannelDelete(c *gin.Context) {
	d := getDB()
	if d == nil {
		writeServiceErr(c, ErrDBNotReady)
		return
	}
	var req idReq
	if err := c.ShouldBindJSON(&req); err != nil {
		errResp(c, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := deleteChannel(d, req.ID); err != nil {
		writeServiceErr(c, err)
		return
	}
	okResp(c, nil)
}

func handleChannelTest(c *gin.Context) {
	d := getDB()
	if d == nil {
		writeServiceErr(c, ErrDBNotReady)
		return
	}
	var req idReq
	if err := c.ShouldBindJSON(&req); err != nil {
		errResp(c, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := testChannel(c.Request.Context(), d, req.ID); err != nil {
		if errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) {
			writeServiceErr(c, err)
			return
		}
		errResp(c, http.StatusBadGateway, err.Error())
		return
	}
	okResp(c, nil)
}

func handleRuleList(c *gin.Context) {
	d := getDB()
	if d == nil {
		writeServiceErr(c, ErrDBNotReady)
		return
	}
	rules, err := listRules(d)
	if err != nil {
		writeServiceErr(c, err)
		return
	}
	okResp(c, rules)
}

func handleRuleSave(c *gin.Context) {
	d := getDB()
	if d == nil {
		writeServiceErr(c, ErrDBNotReady)
		return
	}
	var req saveRulesReq
	if err := c.ShouldBindJSON(&req); err != nil {
		errResp(c, http.StatusBadRequest, "invalid request body")
		return
	}
	rules, err := saveRules(d, req.Rules)
	if err != nil {
		writeServiceErr(c, err)
		return
	}
	okResp(c, rules)
}

func handleDeliveryList(c *gin.Context) {
	d := getDB()
	if d == nil {
		writeServiceErr(c, ErrDBNotReady)
		return
	}
	page, perPage := parsePageQuery(c)
	res, err := listDeliveries(d, page, perPage)
	if err != nil {
		writeServiceErr(c, err)
		return
	}
	okResp(c, res)
}

func handleDeliveryRetry(c *gin.Context) {
	d := getDB()
	if d == nil {
		writeServiceErr(c, ErrDBNotReady)
		return
	}
	var req idReq
	if err := c.ShouldBindJSON(&req); err != nil {
		errResp(c, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := retryDelivery(d, req.ID); err != nil {
		writeServiceErr(c, err)
		return
	}
	okResp(c, nil)
}
