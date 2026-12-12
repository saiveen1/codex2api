package proxy

// Aeon 渠道的准入与模型能力判定。
//
// Aeon 的模型集合与 Codex 官方不同：它跑的是云端 aeon_child 线程，模型 ID
// 形如 gpt-6.2-sol / gpt-6.1-terra / gpt-6-luna。这类模型名不属于 Codex
// 官方目录，必须自己维护一份可路由集合，否则通用 Key 会在模型列表里看到
// 名字却永远调度不到（恒 503）。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/security"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func isAeonRequest(c *gin.Context) bool {
	return requestUpstreamChannel(c) == database.UpstreamChannelAeon
}

// Direct relay calls and asynchronous standby creation do not carry a Handler.
// The service binds its shared settings database once, before starting any workers.
var asbRuntimeDB atomic.Pointer[database.DB]

func BindASBSettingsDB(db *database.DB) { asbRuntimeDB.Store(db) }

func asbAdmissionError(ctx context.Context, db *database.DB) *AeonRPCError {
	if db == nil { // Standalone executor without a settings store.
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	enabled, err := db.ASBEnabled(ctx)
	if err != nil {
		return &AeonRPCError{HTTPStatus: http.StatusServiceUnavailable, Method: "/Settings_Unavailable", Message: "Cannot read the ASB channel setting"}
	}
	if !enabled {
		return &AeonRPCError{HTTPStatus: http.StatusServiceUnavailable, Method: "/Disabled", Message: "Codex ASB is disabled by the administrator"}
	}
	return nil
}

func (h *Handler) rejectAeonEndpoint(c *gin.Context) bool {
	if !isAeonRequest(c) {
		return false
	}
	if err := asbAdmissionError(c.Request.Context(), h.db); err != nil {
		writeOpenAICodedError(c, err.HTTPStatus, "asb_"+strings.ToLower(strings.TrimPrefix(err.Method, "/")), err.Message)
		c.Abort()
		return true
	}
	switch c.Request.Method + " " + c.FullPath() {
	case "POST /v1/responses", "POST /responses", "POST /v1/chat/completions", "POST /chat/completions", "POST /v1/messages", "POST /messages",
		"GET /v1/models", "GET /models", "POST /v1/files", "POST /files", "DELETE /v1/files/:id", "DELETE /files/:id":
		return false
	}
	if c.Request.Method == http.MethodGet && strings.HasSuffix(c.FullPath(), "/responses") && isResponsesWebSocketUpgradeRequest(c.Request) {
		writeOpenAICodedError(c, http.StatusUpgradeRequired, "websocket_not_supported", "Use POST /v1/responses with HTTP streaming for this ASB key")
		c.Abort()
		return true
	}
	writeOpenAICodedError(c, http.StatusBadRequest, "unsupported_channel", "Unsupported endpoint for a Codex ASB key")
	c.Abort()
	return true
}

const aeonSearchSourcesInclude = "web_search_call.action.sources"

// The executor's first-text callback may run on its streaming goroutine.
type aeonFirstToken struct {
	elapsed atomic.Int64
}

func (t *aeonFirstToken) mark(start time.Time) {
	t.elapsed.CompareAndSwap(0, time.Since(start).Nanoseconds())
}

func (t *aeonFirstToken) milliseconds() int {
	return int(time.Duration(t.elapsed.Load()).Milliseconds())
}

func applyAeonResponseUsage(entry *database.UsageLogInput, usage *UsageInfo) {
	if usage == nil {
		return
	}
	entry.PromptTokens, entry.CompletionTokens, entry.TotalTokens = usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens
	entry.InputTokens, entry.OutputTokens, entry.ReasoningTokens, entry.CachedTokens = usage.InputTokens, usage.OutputTokens, usage.ReasoningTokens, usage.CachedTokens
	entry.ImageInputTokens, entry.ImageOutputTokens, entry.CachedImageInputTokens = usage.ImageInputTokens, usage.ImageOutputTokens, usage.CachedImageInputTokens
	applyUsageCacheWritesToLog(entry, usage)
}

func aeonCompletedJSONEvent(ctx context.Context, resp *http.Response) ([]byte, error) {
	body, err := readAllLimitedWithContinuousRetryKeepalive(ctx, resp.Body, maxUpstreamResponseBodyBytes)
	if err != nil {
		return nil, err
	}
	if !gjson.ValidBytes(body) || !gjson.GetBytes(body, "output").IsArray() {
		return nil, errors.New("invalid ASB response JSON")
	}
	var prefix string
	switch gjson.GetBytes(body, "status").String() {
	case "completed":
		prefix = `{"type":"response.completed","response":`
	case "incomplete":
		prefix = `{"type":"response.incomplete","response":`
	default:
		return nil, errors.New("invalid ASB response status")
	}
	return append(append([]byte(prefix), body...), '}'), nil
}

const aeonStreamFailureMessage = "ASB upstream stream failed"

func classifyAeonStreamOutcome(ctxErr, readErr, writeErr error, completed bool, failure []byte) streamOutcome {
	// A terminal frame with a downstream write error was not delivered.
	outcome := classifyStreamOutcome(ctxErr, readErr, writeErr, completed && writeErr == nil)
	if len(failure) > 0 && ctxErr == nil && writeErr == nil {
		outcome = classifyResponseFailedOutcome(failure)
	}
	// Never publish or log upstream diagnostic text: it can contain private
	// request data, URLs, and credential-bearing transport details.
	if outcome.logStatusCode != http.StatusOK {
		outcome.failureMessage = aeonStreamFailureMessage
	}
	return outcome
}

func aeonStreamHTTPStatus(status int) int {
	if status == logStatusUpstreamStreamBreak {
		return http.StatusBadGateway
	}
	return safeAeonHTTPStatus(status)
}

func rejectUnsupportedAeonInput(c *gin.Context, body []byte) bool {
	if !isAeonRequest(c) {
		return false
	}
	plan, err := aeonPlanTools(body)
	if err != nil {
		writeOpenAICodedError(c, http.StatusBadRequest, "unsupported_parameter", err.Error())
		return true
	}
	root := gjson.ParseBytes(body)
	if err := aeonValidateResponsesReasoning(root); err != nil {
		writeOpenAICodedError(c, http.StatusBadRequest, "unsupported_parameter", err.Error())
		return true
	}
	for _, field := range []string{"conversation", "background", "context_management", "access_programs"} {
		v := root.Get(field)
		if v.Exists() && v.Type != gjson.Null && v.Type != gjson.False && v.String() != "" {
			writeOpenAICodedError(c, http.StatusBadRequest, "unsupported_parameter", "ASB does not support "+field)
			return true
		}
	}
	if format := root.Get("text.format"); format.Exists() && format.Type != gjson.Null && format.Get("type").String() != "text" {
		writeOpenAICodedError(c, http.StatusBadRequest, "unsupported_parameter", "ASB supports only the text output format")
		return true
	}
	includes, err := aeonUniqueFileField(root, "include")
	if err != nil || includes.Type != gjson.Null && !includes.IsArray() {
		writeOpenAICodedError(c, http.StatusBadRequest, "unsupported_parameter", "Invalid ASB include field")
		return true
	}
	for _, include := range includes.Array() {
		if include.Type != gjson.String || include.Str != codexReasoningEncryptedContentInclude && !(plan.hasHostedSearch && include.Str == aeonSearchSourcesInclude) {
			writeOpenAICodedError(c, http.StatusBadRequest, "unsupported_parameter", "Unsupported ASB include field")
			return true
		}
	}
	if plan.hasHostedSearch {
		c.Writer.Header().Add("Warning", `299 codex2api "ASB ignores optional hosted web search declarations; hosted web search is unavailable"`)
	}
	return false
}

func aeonRequestReasoningEffort(effort gjson.Result) (string, error) {
	if effort.Type == gjson.Null {
		return "", nil
	}
	if effort.Type == gjson.String {
		if normalized := aeonNormalizeEffort(effort.Str); normalized != "" {
			return normalized, nil
		}
	}
	return "", errors.New("invalid ASB reasoning effort")
}

func aeonValidateResponsesReasoning(root gjson.Result) error {
	if alias, err := aeonUniqueFileField(root, "reasoning_effort"); err != nil || alias.Type != gjson.Null {
		return errors.New("ASB Responses expects reasoning.effort, not reasoning_effort")
	}
	reasoning, err := aeonUniqueFileField(root, "reasoning")
	if err != nil || reasoning.Type != gjson.Null && !reasoning.IsObject() {
		return errors.New("ASB reasoning must be an object")
	}
	summary, err := aeonUniqueFileField(reasoning, "summary")
	if err != nil || summary.Type != gjson.Null && (summary.Type != gjson.String || summary.Str != "auto") {
		return errors.New("ASB supports only automatic reasoning.summary")
	}
	effort, err := aeonUniqueFileField(reasoning, "effort")
	if err != nil {
		return errors.New("duplicate ASB reasoning.effort")
	}
	_, err = aeonRequestReasoningEffort(effort)
	return err
}

// The resumed thread can inherit dynamic tools not present in this request.
func aeonValidateInheritedToolControls(body []byte, count int) error {
	if count == 0 {
		return nil
	}
	if gjson.GetBytes(body, "tool_choice").String() == "none" {
		return errors.New("ASB cannot disable tools on a thread with client tools")
	}
	return nil
}

// A completed delivery has already consumed its parked handle. It can
// only be routed to the account that produced the original answer.
func aeonLookupHTTPReplay(c *gin.Context, owner int64, body []byte) (*aeonResume, int64, error) {
	r, err := aeonLookupContinuation(owner, body, 0, "")
	if err != nil {
		if account := aeonDeliveryAccount(owner, body); account != 0 {
			c.Set("asb_delivery_retry", true)
			return nil, account, nil
		}
	}
	return r, 0, err
}

func consumeAeonModelRequestQuota(c *gin.Context, ctx context.Context, model string) error {
	if c.GetBool("asb_delivery_retry") {
		return nil
	}
	return ConsumeAPIKeyModelRequestQuota(ctx, model)
}

// net/http can buffer a successful small Write and report the connection
// error only on flush. Gin's http.Flusher interface discards that error.
func aeonFlushDelivery(c *gin.Context) error {
	raw, _ := unwrapHTTPResponseWriter(c.Writer)
	if f, ok := raw.(interface{ FlushError() error }); ok {
		if err := f.FlushError(); err != nil {
			return err
		}
	}
	return c.Request.Context().Err()
}

func writeAeonResponseData(c *gin.Context, resp *http.Response, contentType string, data []byte) error {
	c.Header("Content-Type", contentType)
	c.Status(http.StatusOK)
	n, err := c.Writer.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = aeonFlushDelivery(c)
	}
	if err != nil {
		aeonDeliveryFailed(resp)
	}
	return err
}

func aeonHTTPContinuationAccount(c *gin.Context, owner int64, body []byte) (int64, bool) {
	r, account, err := aeonLookupHTTPReplay(c, owner, body)
	if account != 0 {
		return account, false
	}
	if err != nil {
		writeOpenAICodedError(c, http.StatusBadRequest, "invalid_tool_continuation", err.Error())
		return 0, true
	}
	if r == nil {
		return 0, false
	}
	if err := aeonValidateInheritedToolControls(body, r.park.activeTools()); err != nil {
		writeOpenAICodedError(c, http.StatusBadRequest, "unsupported_parameter", err.Error())
		return 0, true
	}
	return r.park.account, false
}

// AeonVisibleModelIDs is the default catalog for ASB accounts without an
// explicit model list.
var AeonVisibleModelIDs = []string{
	"gpt-6.2-sol",
	"gpt-6.2-astra",
	"gpt-6.3-astra",
	"gpt-6.1-terra",
	"gpt-6.1-sol",
	"gpt-6-sol",
	"gpt-6-luna",
	"gpt-6-astra",
	"gpt-5.6-luna",
}

func aeonValidRequestModel(model string) bool {
	return model != "" && len(model) <= 64 && !strings.HasPrefix(model, "aeon/") && security.ValidateModelName(model) == nil
}

func aeonAccountModelIDs(cfg auth.AeonAccountConfig) []string {
	if cfg.AccessToken == "" {
		return nil
	}
	if len(cfg.Models) == 0 {
		return AeonVisibleModelIDs
	}
	ids := make([]string, 0, len(cfg.Models))
	for _, model := range cfg.Models {
		id := strings.TrimPrefix(strings.TrimSpace(model), "aeon/")
		if aeonValidRequestModel(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// aeonResolveModel 把下游模型名收敛成上游真实模型 ID。
// 空模型落到账号 default_model；带 aeon/ 前缀的去掉前缀。
func aeonResolveModel(account *auth.Account, model string) string {
	model = strings.TrimSpace(model)
	model = strings.TrimPrefix(model, "aeon/")
	if model != "" {
		return model
	}
	if account != nil {
		return account.AeonConfig().DefaultModel
	}
	return auth.DefaultAeonModel
}

// aeonAccountSupportsModel 判断该 Aeon 账号能否服务指定模型。
func aeonAccountSupportsModel(account *auth.Account, model string) bool {
	if account == nil || !account.CanUseAeon() {
		return false
	}
	target := aeonResolveModel(account, model)
	for _, id := range aeonAccountModelIDs(account.AeonConfig()) {
		if strings.EqualFold(id, target) {
			return true
		}
	}
	return false
}

// aeonChannelAccountFilterWithGate 是 aeon 渠道 Key 的账号过滤器。
func aeonChannelAccountFilterWithGate(model string, gate modelRateLimitGate) auth.AccountFilter {
	model = strings.TrimSpace(model)
	return func(account *auth.Account) bool {
		if account == nil || !account.CanUseAeon() {
			return false
		}
		routedModel := aeonResolveModel(account, model)
		if gate.blocks(account, routedModel) {
			return false
		}
		return aeonAccountSupportsModel(account, routedModel)
	}
}
