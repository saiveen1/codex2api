package auth

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/codex2api/database"
)

// UpstreamAeon 是 Codex Aeon（codex-cloud-backend 的 aeon_child 线程通道）
// 账号的 upstream_type 判别值。
//
// 与其它 relay 风格通道的根本区别：Aeon 不是无状态推理接口，而是一套
// 「云端 Agent 线程」协议（Prewarm/Attach/AddUserMessage/RespondServerRequest）。
// 因此凭据除了 access_token 之外还必须带 account_id（ChatGPT-Account-Id 头），
// 而 threadId 会话链必须活在进程内存里，不能跨实例共享。
const UpstreamAeon = "aeon"

// Aeon 通道的固定协议常量。取值与 Codex Desktop 客户端实测一致，改动会导致
// 上游拒绝或按不同产品线计费。
const (
	DefaultAeonGRPCURL  = "https://codex-cloud-backend.chatgpt.com/grpc"
	DefaultAeonModel    = "gpt-6.2-sol"
	AeonOriginator      = "Codex Desktop"
	AeonProductSKU      = "codex"
	AeonUserAgent       = "Codex Desktop/26.1201.41126 (Windows; x86_64)"
	AeonOAuthTokenURL   = "https://auth.openai.com/oauth/token"
	AeonOAuthClientID   = "app_EMoamEEZ73f0CkXaXp7hrann"
	AeonWhamUsageURL    = "https://chatgpt.com/backend-api/wham/usage"
	AeonThreadSource    = "aeon_child"
	AeonDefaultSandbox  = "SANDBOX_MODE_DANGER_FULL_ACCESS"
	AeonApprovalNever   = "ASK_FOR_APPROVAL_STRING_NEVER"
	AeonMaxToolChars    = 80000
	AeonBaselineTokens  = 12000
	AeonAttachOpenMS    = 30000
	AeonRPCTimeoutMS    = 150000
	AeonStandbyTTL      = 4 * time.Minute
	AeonMaxStandby      = 2
	AeonMaxChains       = 200
	AeonConvThreadTTL   = 15 * time.Minute
	AeonPendingToolTTL  = 10 * time.Minute
	AeonToolSettleMS    = 250
	AeonMaxConvThreads  = 100
	AeonImageMsgMaxByte = 4*1024*1024 - 256*1024
)

// Aeon 专有凭据键（存于 accounts.credentials JSON）。
const (
	AeonGRPCURLCredentialKey    = "aeon_grpc_url"
	AeonAccountIDCredentialKey  = "aeon_account_id"
	AeonUserAgentCredentialKey  = "aeon_user_agent"
	AeonOriginatorCredentialKey = "aeon_originator"
	AeonDefaultModelCredential  = "aeon_default_model"
)

// AeonCredential holds ASB settings for native Aeon and opted-in Codex accounts.
type AeonCredential struct {
	// Enabled opts a Codex OAuth account into ASB. Native Aeon ignores it.
	Enabled bool `json:"enabled,omitempty"`
	// GRPCURL 覆盖默认的 ASB 端点（自建反代 / 抓包调试用）。
	GRPCURL string `json:"grpc_url,omitempty"`
	// AccountID 是 ChatGPT-Account-Id 头，从 access_token 的 JWT 里解出，
	// 也可显式覆盖。
	AccountID string `json:"account_id,omitempty"`
	// UserAgent / Originator 很少需要改，留空即用官方值。
	UserAgent  string `json:"user_agent,omitempty"`
	Originator string `json:"originator,omitempty"`
	// DefaultModel 是该账号的首选模型，未指定时用 gpt-6.2-sol。
	DefaultModel string `json:"default_model,omitempty"`
}

func (a *Account) isAeonLocked() bool {
	if a == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.UpstreamType), UpstreamAeon) && strings.TrimSpace(a.AccessToken) != ""
}

// CanUseAeon reports whether the dedicated ASB key can use this account.
func (a *Account) CanUseAeon() bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.canUseAeonLocked()
}

func (a *Account) canUseAeonLocked() bool {
	if strings.TrimSpace(a.AccessToken) == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(a.UpstreamType)) {
	case UpstreamAeon:
		return true
	case "", "codex":
		return a.Aeon.Enabled && !strings.EqualFold(strings.TrimSpace(a.CodexAuthMode), CodexAuthModeAgentIdentity) &&
			strings.TrimSpace(a.BaseURL) == "" && strings.TrimSpace(a.APIKey) == ""
	default:
		return false
	}
}

// SetCodexASBEnabled persists the setting and publishes it to local routing
// before returning success, without replacing the live Account object.
func (s *Store) SetCodexASBEnabled(ctx context.Context, id int64, enabled bool) error {
	s.codexASBMu.Lock()
	defer s.codexASBMu.Unlock()
	if err := s.db.SetCodexASBEnabled(ctx, id, enabled); err != nil {
		return err
	}
	s.applyCodexASBEnabled(id, enabled)
	return nil
}

func (s *Store) reloadCodexASB(ctx context.Context, id int64) error {
	s.codexASBMu.Lock()
	defer s.codexASBMu.Unlock()
	row, err := s.db.GetAccountByID(ctx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	s.applyCodexASBEnabled(id, row.CodexASBEnabled())
	return nil
}

func (s *Store) applyCodexASBEnabled(id int64, enabled bool) {
	acc := s.FindByID(id)
	if acc == nil {
		return
	}
	acc.mu.Lock()
	changed := acc.Aeon.Enabled != enabled
	acc.Aeon.Enabled = enabled
	acc.mu.Unlock()
	if changed {
		s.invalidateRoutingSchedulers()
		s.notifySchedulerAvailability()
	}
}

// IsAeon 判断账号是否为 Codex Aeon 上游账号。
func (a *Account) IsAeon() bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.isAeonLocked()
}

// AeonAccountConfig 是线程安全的 Aeon 账号配置快照。
type AeonAccountConfig struct {
	AccessToken  string
	AccountID    string
	GRPCURL      string
	UserAgent    string
	Originator   string
	DefaultModel string
	ProxyURL     string
	Models       []string
}

// AeonConfig 返回线程安全的 Aeon 配置快照。非 Aeon 账号返回零值。
func (a *Account) AeonConfig() AeonAccountConfig {
	if a == nil {
		return AeonAccountConfig{}
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.canUseAeonLocked() {
		return AeonAccountConfig{}
	}
	cfg := AeonAccountConfig{
		AccessToken:  strings.TrimSpace(a.AccessToken),
		ProxyURL:     strings.TrimSpace(a.ProxyURL),
		AccountID:    strings.TrimSpace(a.Aeon.AccountID),
		GRPCURL:      strings.TrimRight(strings.TrimSpace(a.Aeon.GRPCURL), "/"),
		UserAgent:    strings.TrimSpace(a.Aeon.UserAgent),
		Originator:   strings.TrimSpace(a.Aeon.Originator),
		DefaultModel: strings.TrimSpace(a.Aeon.DefaultModel),
	}
	if a.isAeonLocked() || a.codexModelsSource == "" || a.codexModelsSource == database.CodexModelsManual {
		cfg.Models = append([]string(nil), a.Models...)
	}
	if cfg.AccountID == "" {
		cfg.AccountID = strings.TrimSpace(a.AccountID)
	}
	if cfg.AccountID == "" {
		cfg.AccountID = aeonAccountIDFromJWT(cfg.AccessToken)
	}
	if cfg.GRPCURL == "" {
		cfg.GRPCURL = DefaultAeonGRPCURL
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = AeonUserAgent
	}
	if cfg.Originator == "" {
		cfg.Originator = AeonOriginator
	}
	if cfg.DefaultModel == "" {
		cfg.DefaultModel = DefaultAeonModel
	}
	return cfg
}

// aeonAccountIDFromJWT 从 ChatGPT access_token 的 JWT payload 里取 chatgpt_account_id。
// 取不到就返回空串，由调用方决定是否放行（无 account_id 对个人号仍可用）。
func aeonAccountIDFromJWT(token string) string {
	token = strings.TrimSpace(token)
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	if authClaim, ok := claims["https://api.openai.com/auth"].(map[string]any); ok {
		if v, ok := authClaim["chatgpt_account_id"].(string); ok && v != "" {
			return v
		}
	}
	if v, ok := claims["account_id"].(string); ok {
		return v
	}
	return ""
}

// AeonAccessTokenExpiry 返回 access_token 的过期时刻。解不出返回零值。
func AeonAccessTokenExpiry(token string) time.Time {
	token = strings.TrimSpace(token)
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp <= 0 {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}
