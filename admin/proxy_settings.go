package admin

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

type proxySettingsResponse struct {
	AutoUnbindDeactivatedProxyEnabled bool `json:"auto_unbind_deactivated_proxy_enabled"`
}

func (h *Handler) GetProxySettings(c *gin.Context) {
	enabled, err := h.db.LoadAutoUnbindDeactivatedProxyEnabled(c.Request.Context())
	if err != nil {
		writeError(c, http.StatusInternalServerError, "读取代理设置失败")
		return
	}
	c.JSON(http.StatusOK, proxySettingsResponse{AutoUnbindDeactivatedProxyEnabled: enabled})
}

func (h *Handler) UpdateProxySettings(c *gin.Context) {
	var req struct {
		AutoUnbindDeactivatedProxyEnabled *bool `json:"auto_unbind_deactivated_proxy_enabled" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, "代理设置请求不完整或格式无效")
		return
	}
	enabled := *req.AutoUnbindDeactivatedProxyEnabled
	h.settingsUpdateMu.Lock()
	defer h.settingsUpdateMu.Unlock()
	if err := h.db.SaveAutoUnbindDeactivatedProxyEnabled(c.Request.Context(), enabled); err != nil {
		writeError(c, http.StatusInternalServerError, "保存代理设置失败")
		return
	}
	h.store.SetAutoUnbindDeactivatedProxyEnabled(enabled)
	c.JSON(http.StatusOK, proxySettingsResponse{AutoUnbindDeactivatedProxyEnabled: enabled})
}
