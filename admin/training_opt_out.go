package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/internal/openaiidentity"
	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
)

const trainingOptOutRoute = "/accounts/:id/training-opt-out"

type trainingOptOutSubmitFunc func(context.Context, *auth.Store, *auth.Account, string, string) (string, error)

var (
	errTrainingOptOutUnavailable     = errors.New("training opt-out account verification unavailable")
	errTrainingOptOutNotFound        = errors.New("training opt-out account not found")
	errTrainingOptOutIneligible      = errors.New("training opt-out account is ineligible")
	errImportTrainingOptOutSkip      = errors.New("training opt-out import is no longer eligible")
	errTrainingOptOutReceiptNotSaved = errors.New("training opt-out receipt not saved")
	errTrainingOptOutIdentityChanged = errors.New("training opt-out account identity changed")
)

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

	status, err := h.submitAccountTrainingOptOut(c.Request.Context(), id, nil)
	switch {
	case errors.Is(err, errTrainingOptOutNotFound):
		writeError(c, http.StatusNotFound, "账号不存在或已移除")
	case errors.Is(err, errTrainingOptOutUnavailable):
		writeError(c, http.StatusServiceUnavailable, "暂时无法核验账号")
	case errors.Is(err, errTrainingOptOutIneligible):
		writeError(c, http.StatusConflict, "仅支持具有有效凭据的活跃原生 Codex OAuth 账号")
	case errors.Is(err, errTrainingOptOutIdentityChanged):
		writeError(c, http.StatusConflict, "上游已返回回执，但账号身份已变化；未将结果记到当前账号")
	case errors.Is(err, errTrainingOptOutReceiptNotSaved):
		writeError(c, http.StatusServiceUnavailable, "上游已返回回执，但本地保存失败；请在 ChatGPT 数据控制中核实")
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

// expected pins an automatic attempt to the runtime account created by this
// import, never a replacement installed by reimport/recovery while queued.
func (h *Handler) submitAccountTrainingOptOut(parent context.Context, id int64, expected *auth.Account) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	if h.store == nil || h.db == nil {
		return "", errTrainingOptOutUnavailable
	}
	account := h.store.FindByID(id)
	if account == nil {
		return "", errTrainingOptOutNotFound
	}
	if expected != nil && account != expected {
		return "", errImportTrainingOptOutSkip
	}
	// Another process can delete or replace an account before our pool catches up.
	row, err := h.db.GetAccountByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errTrainingOptOutNotFound
	}
	if err != nil {
		return "", errTrainingOptOutUnavailable
	}
	if expected != nil {
		if accountAccessTokenType(row) == accessTokenTypeCodexAT {
			return "", errTrainingOptOutIneligible
		}
		// Some identities become known only after an import refresh/probe. A
		// read-only check also handles duplicates when usage probes are disabled.
		email := row.GetCredential("email")
		route := openaiidentity.EffectiveWorkspaceID(row.GetCredential("workspace_id"), row.GetCredentialStringMap("custom_headers"))
		if email != "" && route != "" {
			duplicate, err := h.db.FindActiveAccountByOAuthRouteIdentity(ctx, email, route, id)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", errTrainingOptOutUnavailable
			}
			if duplicate != 0 {
				return "", errImportTrainingOptOutSkip
			}
		}
		// Read shared state, not process-local settings, at the dispatch boundary.
		if !h.importTrainingOptOutEnabled(ctx) {
			return "", errImportTrainingOptOutSkip
		}
	}
	token, workspace := account.TrainingOptOutBearer(row)
	if token == "" || h.store.FindByID(id) != account {
		return "", errTrainingOptOutIneligible
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	submit := h.trainingOptOutSubmit
	if submit == nil {
		submit = proxy.SetTrainingOptOut
	}
	status, err := submit(ctx, h.store, account, token, workspace)
	if err != nil || (status != "confirmed" && status != "submitted") {
		return status, err
	}
	receipt := database.TrainingOptOutReceipt{Status: status, ObservedAtMS: time.Now().UnixMilli()}
	// Commit only the observed receipt, even if the HTTP client disconnects.
	saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(parent), 3*time.Second)
	defer cancelSave()
	saved, err := h.db.SaveTrainingOptOutReceipt(saveCtx, id, row.CredentialGeneration, receipt)
	if err != nil {
		log.Printf("training_opt_out account_id=%d receipt=%s persistence_failed", id, status)
		return "", errTrainingOptOutReceiptNotSaved
	}
	if !saved {
		return "", errTrainingOptOutIdentityChanged
	}
	return status, nil
}

func (h *Handler) importTrainingOptOutEnabled(ctx context.Context) bool {
	if h == nil || h.store == nil || h.db == nil || ctx.Err() != nil {
		return false
	}
	enabled, err := h.db.LoadImportTrainingOptOutEnabled(ctx)
	if err != nil && ctx.Err() == nil {
		log.Printf("import_training_opt_out status=skipped reason=setting_unavailable")
	}
	return err == nil && enabled
}

func (h *Handler) runImportedAccountTrainingOptOut(ctx context.Context, account *auth.Account) {
	id := account.ID()
	status, err := h.submitAccountTrainingOptOut(ctx, id, account)
	switch {
	case errors.Is(err, errImportTrainingOptOutSkip), errors.Is(err, errTrainingOptOutNotFound), errors.Is(err, errTrainingOptOutIneligible), errors.Is(err, context.Canceled):
		status = "skipped"
	case err != nil || (status != "confirmed" && status != "submitted"):
		status = "failed"
	}
	logImportTrainingOptOut(id, status)
}

// New rows only: reuse normal import refresh and the bounded workers. Usage
// probing retains its own switch; opting out does not turn on quota probes.
func (h *Handler) scheduleNewImportedAccountWarmup(account *auth.Account, source string, trainingOptOut bool) {
	if h.store == nil || account == nil {
		return
	}
	id := account.ID()
	if !trainingOptOut {
		h.scheduleImportedAccountWarmup(account, id, source)
		return
	}
	if account.GetAccessToken() == "" {
		h.runImportProbeTask(func(ctx context.Context) {
			h.refreshImportedAccountWithRetry(ctx, id, source+"_refresh", 0, account)
		})
		return
	}
	h.runImportProbeTask(func(ctx context.Context) {
		h.probeImportedAccountUsage(ctx, id, source)
		h.runImportedAccountTrainingOptOut(ctx, account)
	})
}

func logImportTrainingOptOut(id int64, status string) {
	log.Printf("import_training_opt_out account_id=%d status=%s", id, status)
}

// Keep the importer's existing credential handling for compatibility, but do
// not automate the setting for records explicitly marked as a different kind.
func nativeCodexTrainingOptOutSource(platform, kind, upstream, authMode string) bool {
	normalize := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	platform, kind, upstream, authMode = normalize(platform), normalize(kind), normalize(upstream), normalize(authMode)
	return (platform == "" || platform == "openai" || platform == "codex") &&
		(kind == "" || kind == "codex" || kind == "oauth") &&
		(upstream == "" || upstream == "codex") && (authMode == "" || authMode == "oauth")
}
