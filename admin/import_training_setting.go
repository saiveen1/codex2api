package admin

import (
	"net/http"
	"reflect"

	"github.com/gin-gonic/gin"
)

// An explicit, single-field save is consent for future imports, not a command to scan accounts.
func (h *Handler) updateImportTrainingOptOut(c *gin.Context, req updateSettingsReq) {
	enabled := *req.ImportTrainingOptOutEnabled
	req.ImportTrainingOptOutEnabled = nil
	if !reflect.ValueOf(req).IsZero() {
		writeError(c, http.StatusBadRequest, "导入隐私设置必须单独保存")
		return
	}
	if err := h.db.SaveImportTrainingOptOutEnabled(c.Request.Context(), enabled); err != nil {
		writeError(c, http.StatusInternalServerError, "保存导入隐私设置失败")
		return
	}
	h.GetSettings(c)
}
