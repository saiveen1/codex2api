package admin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/internal/oauthgateway/service"
	"github.com/codex2api/internal/oauthgateway/upstream"
	"github.com/codex2api/internal/openaiidentity"
	"github.com/tidwall/gjson"
)

type oauthGatewayTarget struct{ h *Handler }

func (t oauthGatewayTarget) Groups(ctx context.Context) ([]upstream.Group, error) {
	groups, err := t.h.db.ListAccountGroups(ctx)
	if err != nil {
		return nil, errors.New("local account groups unavailable")
	}
	out := make([]upstream.Group, 0, len(groups))
	for _, group := range groups {
		if group.Channel == database.AccountGroupChannelCodex {
			out = append(out, upstream.Group{ID: group.ID, Name: group.Name})
		}
	}
	return out, nil
}

func (t oauthGatewayTarget) AccountResult(ctx context.Context, id int64) service.AccountResult {
	row, err := t.h.db.GetAccountByID(ctx, id)
	if err != nil || row.Platform != "openai" || row.Type != "oauth" {
		return service.AccountResult{}
	}
	result := service.AccountResult{
		WorkspaceID:    openaiidentity.NormalizeWorkspaceID(row.GetCredential("workspace_id")),
		WorkspaceName:  row.GetCredential("workspace_name"),
		PlanType:       row.GetCredential("plan_type"),
		RuntimeProxyID: t.h.db.OAuthGatewayProxyID(ctx, row.ProxyURL),
	}
	if ids, err := t.h.db.GetAccountGroupIDs(ctx, id); err == nil {
		result.GroupIDs = &ids
	}
	return result
}

func (t oauthGatewayTarget) ValidateRuntimeDestination(ctx context.Context, groupIDs []int64, usage map[string]int) (map[string]int64, error) {
	if t.h.db == nil {
		return nil, database.ErrOAuthGatewayState
	}
	if len(groupIDs) > 0 {
		groups, err := t.Groups(ctx)
		if err != nil {
			return nil, err
		}
		available := make(map[int64]bool, len(groups))
		for _, group := range groups {
			available[group.ID] = true
		}
		for _, id := range groupIDs {
			if !available[id] {
				return nil, oauthGatewayFault(400, "invalid_groups", "请选择存在的 Codex 分组。")
			}
		}
	}
	for raw := range usage {
		normalized, err := normalizeManagedProxyURL(raw)
		if len(raw) > 4096 || err != nil || normalized != raw {
			return nil, oauthGatewayFault(400, "invalid_runtime_proxy", "账号运行代理地址无效；不会回退直连。")
		}
	}
	if len(usage) == 0 {
		return nil, nil
	}
	proxies, err := t.h.db.ListEnabledProxyInventory(ctx)
	if err != nil {
		return nil, errors.New("runtime proxy registry unavailable")
	}
	var counts map[string]int64
	claims := make(map[string]int64)
	matched := 0
	for _, p := range proxies {
		count, selected := usage[p.URL]
		if !selected {
			continue
		}
		matched++
		if !p.Exclusive {
			continue
		}
		if counts == nil {
			counts, err = t.h.db.CountAccountsByProxyURL(ctx)
			if err != nil {
				return nil, errors.New("runtime proxy bindings unavailable")
			}
		}
		if len(p.AllowedAccountIDs) != 0 || counts[p.URL] != 0 {
			return nil, oauthGatewayFault(400, "runtime_proxy_unavailable", "所选专用代理已授权或绑定给其他账号，请换一条空闲专用代理。")
		}
		if count != 1 {
			return nil, oauthGatewayFault(400, "runtime_proxy_exclusive_requires_one_account", "每条专用代理只能分配给一个账号；请检查批量默认与逐账号设置。")
		}
		claims[p.URL] = p.ID
	}
	if matched != len(usage) {
		return nil, oauthGatewayFault(400, "runtime_proxy_unavailable", "请在代理管理中登记并启用运行代理，且代理测试不能失败；不会回退直连。")
	}
	return claims, nil
}

func oauthGatewayImportFailure(code string) (upstream.ImportResult, error) {
	return upstream.ImportResult{Total: 1, Failed: 1}, service.LocalImportError(code)
}

// Only explicit workspace metadata is eligible; the account's own name may be an email.
func oauthGatewayWorkspaceName(raw json.RawMessage, workspaceID string) string {
	paths := []string{"workspace_name"} // A matched batch summary is carried here by ValidateDelivery.
	if field := gjson.GetBytes(raw, "extra.oauth_workspace.id"); field.Type == gjson.String && openaiidentity.NormalizeWorkspaceID(field.Str) == workspaceID && openaiidentity.ValidWebWorkspaceID(workspaceID) {
		paths = append(paths, "extra.oauth_workspace.name")
	}
	paths = append(paths, "credentials.workspace_name", "extra.workspace_name", "credentials.chatgpt_account_name")
	for _, path := range paths {
		if field := gjson.GetBytes(raw, path); field.Type == gjson.String {
			if name := upstream.NormalizeWorkspaceName(field.Str); name != "" {
				return name
			}
		}
	}
	return ""
}

func setOAuthGatewayEnvironment(credentials map[string]any, raw json.RawMessage) {
	if environment := upstream.KnownEnvironment(gjson.GetBytes(raw, upstream.EnvironmentCredential).Str); environment != "" {
		credentials[upstream.EnvironmentCredential] = environment
	}
}

// Import uses the ordinary account parser and database/runtime entry points,
// without making an HTTP request to our own administrator endpoint. This is not
// a recovery upsert: even a freshly authorized duplicate cannot replace a newer
// credential or change the existing account's proxy, groups, status or history.
func (t oauthGatewayTarget) Import(ctx context.Context, raw json.RawMessage, groupIDs []int64, runtimeProxy string, pauseAutoDetection bool) (upstream.ImportResult, error) {
	return t.importAccount(ctx, raw, groupIDs, runtimeProxy, 0, pauseAutoDetection)
}

func (t oauthGatewayTarget) ImportExclusive(ctx context.Context, raw json.RawMessage, groupIDs []int64, runtimeProxy string, exclusiveID int64, pauseAutoDetection bool) (upstream.ImportResult, error) {
	return t.importAccount(ctx, raw, groupIDs, runtimeProxy, exclusiveID, pauseAutoDetection)
}

func (t oauthGatewayTarget) importAccount(ctx context.Context, raw json.RawMessage, groupIDs []int64, runtimeProxy string, exclusiveID int64, pauseAutoDetection bool) (upstream.ImportResult, error) {
	var result struct {
		Platform string `json:"platform"`
		Type     string `json:"type"`
		sub2apiAccountEntry
	}
	if len(raw) > 1<<20 || json.Unmarshal(raw, &result) != nil || result.Platform != "openai" || result.Type != "oauth" {
		return oauthGatewayImportFailure("invalid_gateway_account")
	}
	c := result.Credentials
	if c.AuthMode != "" || c.AgentIdentity != nil || c.AgentPrivateKey != "" || c.AgentRuntimeID != "" || strings.TrimSpace(c.RefreshToken) == "" || strings.TrimSpace(c.AccessToken) == "" {
		return oauthGatewayImportFailure("invalid_gateway_account")
	}
	tokens := sub2apiAccountEntryToTokens(result.sub2apiAccountEntry)
	if len(tokens) != 1 {
		return oauthGatewayImportFailure("invalid_gateway_account")
	}
	seed := importTokenSeed(tokens[0], nil)
	workspace := openaiidentity.NormalizeWorkspaceID(c.ChatGPTAccountID)
	user := strings.TrimSpace(c.ChatGPTUserID)
	tokenEmail, tokenWorkspace := openaiidentity.TokenIdentity(c.IDToken, c.AccessToken)
	if tokenEmail != "" && (!strings.EqualFold(tokenEmail, seed.email) || (workspace != "" && tokenWorkspace != workspace)) {
		return oauthGatewayImportFailure("gateway_identity_mismatch")
	}
	if (seed.workspaceID != "" && workspace != "" && seed.workspaceID != workspace) || (seed.userID != "" && user != "" && seed.userID != user) {
		return oauthGatewayImportFailure("gateway_identity_mismatch")
	}
	usage := make(map[string]int)
	if runtimeProxy != "" {
		usage[runtimeProxy] = 1
	}
	claims, err := t.ValidateRuntimeDestination(ctx, groupIDs, usage)
	if err != nil || claims[runtimeProxy] != exclusiveID {
		return oauthGatewayImportFailure("invalid_import_destination")
	}
	if workspace == "" || user == "" {
		if exclusiveID > 0 {
			if seed.invalidWorkspace {
				return oauthGatewayImportFailure("gateway_identity_mismatch")
			}
			// An unclaimed exclusive proxy is not available to an accountless probe.
			// Prefer the identity already normalized from the delivered credentials.
			if workspace == "" {
				workspace = seed.workspaceID
			}
			if user == "" {
				user = seed.userID
			}
			if !openaiidentity.ValidWebWorkspaceID(workspace) || user == "" {
				return oauthGatewayImportFailure("gateway_identity_unverified")
			}
		} else {
			if workspace != "" {
				seed.accountID, seed.workspaceID = workspace, workspace
			}
			if user != "" {
				seed.userID = user
			}
			var identityErr error
			seed, identityErr = t.h.prepareTokenCredentialSeed(ctx, seed, runtimeProxy, 0)
			if identityErr != nil {
				return oauthGatewayImportFailure("gateway_identity_mismatch")
			}
			if seed.workspaceDiagnostic != "" || !openaiidentity.ValidWebWorkspaceID(seed.workspaceID) || seed.userID == "" {
				return oauthGatewayImportFailure("gateway_identity_unverified")
			}
			workspace, user = seed.workspaceID, seed.userID
		}
	}
	if !openaiidentity.ValidWebWorkspaceID(workspace) || user == "" || seed.email == "" {
		return oauthGatewayImportFailure("gateway_identity_mismatch")
	}
	seed.accountID, seed.workspaceID, seed.userID = workspace, workspace, user
	workspaceName := oauthGatewayWorkspaceName(raw, workspace)
	if workspaceName == "" {
		workspaceName = upstream.NormalizeWorkspaceName(seed.workspaceName)
		if workspaceName == "" && !seed.identityPrepared && t.h.store != nil && exclusiveID == 0 {
			if egress, usable := t.h.store.ResolveUsableProxyForAccount(&auth.Account{ProxyURL: runtimeProxy}); usable {
				identity := auth.CodexWorkspaceIdentity{WorkspaceID: workspace, UserID: user, Email: seed.email}
				workspaceName = upstream.NormalizeWorkspaceName(auth.LookupCodexWorkspaceName(ctx, identity, seed.accessToken, egress))
			}
		}
	}
	t.h.mergeDuplicateMu.Lock()
	defer t.h.mergeDuplicateMu.Unlock()
	duplicateID, err := t.h.findOAuthIdentityDuplicate(ctx, seed, 0)
	if err != nil {
		return oauthGatewayImportFailure("local_lookup_failed")
	}
	if duplicateID == 0 {
		duplicateID, err = t.h.findCredentialWorkspaceRouteDuplicate(ctx, seed, 0)
		if err != nil {
			return oauthGatewayImportFailure("local_lookup_failed")
		}
	}
	if duplicateID > 0 {
		return oauthGatewayImportFailure("existing_account_requires_review")
	}
	name := strings.TrimSpace(result.Name)
	if name == "" {
		name = seed.email
	}
	if timezone := gjson.GetBytes(raw, upstream.TimezoneCredential); timezone.Type == gjson.String && validateAccountTimezone(timezone.Str) == nil {
		seed.newAccountTimezone = strings.TrimSpace(timezone.Str)
	}
	credentials := t.h.newCodexAccountCredentials(seed)
	setOAuthGatewayEnvironment(credentials, raw)
	if workspaceName != "" {
		credentials["workspace_name"] = workspaceName
	}
	id, err := t.h.db.ImportOAuthGatewayAccount(ctx, name, credentials, runtimeProxy, groupIDs, pauseAutoDetection, exclusiveID)
	if errors.Is(err, database.ErrOAuthGatewayProxyUnavailable) || errors.Is(err, database.ErrProxyAccessConflict) {
		return oauthGatewayImportFailure("invalid_import_destination")
	}
	if err != nil {
		// A lost COMMIT response may already have inserted an account. Never
		// classify arbitrary SQL errors as proof that another write is safe.
		return upstream.ImportResult{}, service.LocalImportError("import_outcome_unknown")
	}
	accepted := upstream.ImportResult{Total: 1, Success: 1, CreatedIDs: []int64{id}}
	t.h.invalidateAccountSnapshotCaches()
	t.h.db.InsertAccountEventAsync(id, "added", "oauth_gateway")
	if t.h.store != nil {
		if err := t.h.store.LoadAccountByID(ctx, id); err != nil {
			return accepted, service.LocalImportError("runtime_load_pending")
		}
		account := t.h.store.FindByID(id)
		if account != nil && account.GetAccessToken() != "" &&
			nativeCodexTrainingOptOutSource(result.Platform, result.Type, c.UpstreamType, c.AuthMode) && t.h.importTrainingOptOutEnabled(ctx) {
			t.h.scheduleNewImportedAccountWarmup(account, "oauth_gateway", true)
		} else {
			t.h.triggerImportedAccountUsageProbe(id, "oauth_gateway")
		}
	}
	return accepted, nil
}
