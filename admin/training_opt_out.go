package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
)

const trainingOptOutRoute = "/accounts/:id/training-opt-out"

type trainingOptOutSubmitFunc func(context.Context, *auth.Store, *auth.Account, string, string) (string, error)

func (h *Handler) TrainingOptOut(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(c, http.StatusBadRequest, "无效的账号 ID")
		return
	}
	if c.ContentType() != "application/json" || c.Request.URL.RawQuery != "" {
		writeError(c, http.StatusBadRequest, "请使用 JSON 明确确认关闭训练数据共享")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 512))
	var confirmation bytes.Buffer
	if err != nil || json.Compact(&confirmation, body) != nil || confirmation.String() != `{"confirmed":true}` {
		writeError(c, http.StatusBadRequest, "请明确确认关闭训练数据共享")
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	if h.store == nil || h.db == nil {
		writeError(c, http.StatusServiceUnavailable, "暂时无法核验账号")
		return
	}
	account := h.store.FindByID(id)
	if account == nil {
		writeError(c, http.StatusNotFound, "账号不存在或已移除")
		return
	}
	// A second process can delete or replace an account before the runtime pool catches up.
	row, err := h.db.GetAccountByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(c, http.StatusNotFound, "账号不存在或已移除")
		return
	}
	if err != nil {
		writeError(c, http.StatusServiceUnavailable, "暂时无法核验账号")
		return
	}
	token, workspace := account.TrainingOptOutBearer(row)
	if token == "" || h.store.FindByID(id) != account {
		writeError(c, http.StatusConflict, "仅支持具有有效凭据的活跃原生 Codex OAuth 账号")
		return
	}

	submit := h.trainingOptOutSubmit
	if submit == nil {
		submit = proxy.SetTrainingOptOut
	}
	status, err := submit(ctx, h.store, account, token, workspace)
	switch {
	case errors.Is(err, proxy.ErrTrainingOptOutEgress):
		writeError(c, http.StatusConflict, "账号出口不可用")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(c, http.StatusGatewayTimeout, "上游请求超时，无法确认结果")
	case err != nil || (status != "confirmed" && status != "submitted"):
		writeError(c, http.StatusBadGateway, "上游拒绝请求或未提供可信回执")
	default:
		c.JSON(http.StatusOK, gin.H{"status": status})
	}
}
