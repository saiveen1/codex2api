package proxy

// Aeon 渠道的准入与模型能力判定。
//
// Aeon 的模型集合与 Codex 官方不同：它跑的是云端 aeon_child 线程，模型 ID
// 形如 gpt-6.2-sol / gpt-6.1-terra / gpt-6-luna。这类模型名不属于 Codex
// 官方目录，必须自己维护一份可路由集合，否则通用 Key 会在模型列表里看到
// 名字却永远调度不到（恒 503）。

import (
	"net/http"
	"strings"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func isAeonRequest(c *gin.Context) bool {
	return requestUpstreamChannel(c) == database.UpstreamChannelAeon
}

func rejectAeonEndpoint(c *gin.Context) bool {
	if !isAeonRequest(c) {
		return false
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

func rejectUnsupportedAeonInput(c *gin.Context, body []byte) bool {
	if !isAeonRequest(c) {
		return false
	}
	if err := validateAeonToolRequest(body); err != nil {
		writeOpenAICodedError(c, http.StatusBadRequest, "unsupported_parameter", err.Error())
		return true
	}
	root := gjson.ParseBytes(body)
	for _, field := range []string{"conversation", "background", "context_management"} {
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
	for _, include := range root.Get("include").Array() {
		if include.String() != codexReasoningEncryptedContentInclude {
			writeOpenAICodedError(c, http.StatusBadRequest, "unsupported_parameter", "Unsupported ASB include field")
			return true
		}
	}
	return false
}

// AeonVisibleModelIDs 是 Aeon 通道默认对外暴露的模型集合。
// 账号显式配置了 models 列表时以账号列表为准，这里只是缺省值。
var AeonVisibleModelIDs = []string{
	"gpt-6.2-sol",
	"gpt-6.2-astra",
	"gpt-6.1-terra",
	"gpt-6.1-sol",
	"gpt-6-sol",
	"gpt-6-luna",
	"gpt-6-astra",
	"gpt-5.6-luna",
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
	if !account.CanUseAeon() {
		return false
	}
	cfg := account.AeonConfig()
	if cfg.AccessToken == "" {
		return false
	}
	target := aeonResolveModel(account, model)
	if target == "" {
		return false
	}
	// 账号显式声明模型列表时，只服务列表内的模型。
	if len(cfg.Models) > 0 {
		for _, m := range cfg.Models {
			if strings.EqualFold(strings.TrimSpace(m), target) {
				return true
			}
		}
		return false
	}
	// 未声明列表：放行默认集合，同时允许账号自定义 default_model。
	for _, m := range AeonVisibleModelIDs {
		if strings.EqualFold(m, target) {
			return true
		}
	}
	return strings.EqualFold(cfg.DefaultModel, target)
}

// aeonChannelAccountFilterWithGate 是 aeon 渠道 Key 的账号过滤器。
func aeonChannelAccountFilterWithGate(model string, gate modelRateLimitGate) auth.AccountFilter {
	model = strings.TrimSpace(model)
	return func(account *auth.Account) bool {
		if !account.CanUseAeon() {
			return false
		}
		routedModel := aeonResolveModel(account, model)
		if gate.blocks(account, routedModel) {
			return false
		}
		return aeonAccountSupportsModel(account, routedModel)
	}
}
