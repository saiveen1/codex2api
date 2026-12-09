package proxy

// Aeon 渠道的准入与模型能力判定。
//
// Aeon 的模型集合与 Codex 官方不同：它跑的是云端 aeon_child 线程，模型 ID
// 形如 gpt-6.2-sol / gpt-6.1-terra / gpt-6-luna。这类模型名不属于 Codex
// 官方目录，必须自己维护一份可路由集合，否则通用 Key 会在模型列表里看到
// 名字却永远调度不到（恒 503）。

import (
	"strings"

	"github.com/codex2api/auth"
)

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
	if account == nil || !account.IsAeon() {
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
		if account == nil || !account.IsAeon() {
			return false
		}
		routedModel := aeonResolveModel(account, model)
		if gate.blocks(account, routedModel) {
			return false
		}
		return aeonAccountSupportsModel(account, routedModel)
	}
}
