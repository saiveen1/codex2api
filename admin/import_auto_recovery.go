package admin

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/codex2api/database"
	"github.com/codex2api/internal/oauthgateway/service"
	"github.com/codex2api/internal/openaiidentity"
	"github.com/codex2api/proxy"
	"golang.org/x/sync/errgroup"
)

// Kept only in the import pipeline; never an account note, credential-map field,
// dedupe key or response. Persisted material belongs to the encrypted gateway store.
type importRecoveryMaterial struct {
	password string
	totp     string
}

func parseImportRecoveryNotes(raw json.RawMessage) *importRecoveryMaterial {
	var notes string
	if json.Unmarshal(raw, &notes) != nil {
		return nil
	}
	split := strings.LastIndexByte(notes, '+')
	if split <= 0 {
		return nil
	}
	password := notes[:split]
	secret := strings.TrimSpace(notes[split+1:])
	if !utf8.ValidString(password) || strings.ContainsRune(password, utf8.RuneError) || utf8.RuneCountInString(password) > 1024 || strings.ContainsAny(password, "\r\n\x00") || len(secret) < 16 || len(secret) > 64 {
		return nil
	}
	for _, ch := range secret {
		if !(ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch >= '2' && ch <= '7') {
			return nil
		}
	}
	secret = strings.ToUpper(secret)
	if _, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret); err != nil {
		return nil
	}
	return &importRecoveryMaterial{password: password, totp: secret}
}

type importRecoverySummary struct {
	Recognized     int `json:"recognized"`
	Enabled        int `json:"enabled"`
	Queued         int `json:"queued"`
	AlreadyEnabled int `json:"already_enabled"`
	Unverified     int `json:"unverified"`
	Skipped        int `json:"skipped"`
	Failed         int `json:"failed"`
}

func (s *importRecoverySummary) warning() string {
	if s != nil && s.Failed > 0 {
		return "账号导入结果不受影响，但部分 401 自动恢复未能确认启用；请检查 OAuth 网关配置和恢复列表，不要盲目重复导入。"
	}
	return ""
}

type importRecoveryTarget struct {
	material                    importRecoveryMaterial
	identifier, user, workspace string
	fingerprint                 [32]byte
	conflicting                 bool
}

type importRecoveryCollector struct {
	sync.Mutex
	recognized int
	targets    map[int64]importRecoveryTarget
	states     map[int64]service.EnrollmentState
	duplicates []importToken
}

func (h *Handler) newImportRecoveryCollector(enabled bool, tokens []importToken) *importRecoveryCollector {
	if !enabled {
		return nil
	}
	out := &importRecoveryCollector{targets: map[int64]importRecoveryTarget{}}
	// A stop issued while import writes are running must win over this older request.
	if runtime := h.oauthGateway; runtime != nil && !runtime.stopped.Load() {
		out.states, _ = runtime.app.EnrollmentStates()
	}
	for _, t := range tokens {
		if t.recoveryMaterial != nil {
			out.recognized++
		}
	}
	return out
}

func (c *importRecoveryCollector) add(id int64, token importToken) {
	if c == nil || id <= 0 || token.recoveryMaterial == nil || token.refreshToken == "" {
		return
	}
	seed := importTokenSeed(token, nil)
	workspace := openaiidentity.NormalizeWorkspaceID(seed.workspaceID)
	if workspace == "" {
		workspace = openaiidentity.NormalizeWorkspaceID(seed.accountID)
	}
	next := importRecoveryTarget{material: *token.recoveryMaterial, identifier: strings.ToLower(strings.TrimSpace(seed.email)), user: seed.userID, workspace: workspace, fingerprint: sha256.Sum256([]byte(importTokenCredentialFingerprint(token, nil)))}
	c.Lock()
	defer c.Unlock()
	if old, exists := c.targets[id]; exists && old != next {
		next.conflicting = true
	}
	c.targets[id] = next
}

func (h *Handler) preserveImportRecoveryFailure(row *database.AccountRow, token importToken) bool {
	if token.refreshToken == "" {
		return false
	}
	snap, err := database.OAuthRecoverySnapshot(row)
	if err != nil {
		return false
	}
	seed := importTokenSeed(token, nil)
	workspace := openaiidentity.NormalizeWorkspaceID(seed.workspaceID)
	if workspace == "" {
		workspace = openaiidentity.NormalizeWorkspaceID(seed.accountID)
	}
	if !strings.EqualFold(seed.email, snap.Identifier) || seed.userID != snap.Identity.ChatGPTUserID || (!snap.PersonalFree && workspace != snap.Identity.ChatGPTAccountID) {
		return false
	}
	status, cooldown, diagnostic := row.Status, row.CooldownReason, row.ErrorMessage+" "+row.GetCredential("codex_refresh_error")
	if h.store != nil {
		if account := h.store.FindByID(row.ID); account != nil {
			live := account.GetAccountLiveUsageSnapshot()
			if live.CredentialGeneration == snap.Generation && live.CredentialFamilyID == snap.Family && live.CooldownReason == "unauthorized" {
				status, cooldown = live.Status, live.CooldownReason
				diagnostic += " " + live.ErrorMessage
			}
		}
	}
	blocked, needed := recoveryEnrollmentHealth(status, cooldown, diagnostic)
	return !blocked && needed
}

func (h *Handler) detectImportedRecovery(ctx context.Context, row *database.AccountRow, entry importRecoveryTarget) (service.RecoverySnapshot, bool) {
	seed := tokenCredentialSeedFromAccountRow(row)
	if h.store == nil || seed.accessToken == "" || seed.accessTokenType == accessTokenTypeCodexAT ||
		!nativeCodexTrainingOptOutSource(row.Platform, row.Type, row.GetCredential("upstream_type"), row.GetCredential("auth_mode")) {
		return service.RecoverySnapshot{}, false
	}
	override, err := openaiidentity.WorkspaceOverrideFromHeadersChecked(seed.customHeaders)
	if err != nil {
		return service.RecoverySnapshot{}, false
	}
	account := accountFromCredentialSeed(row.ID, row.ProxyURL, seed)
	account.AccountID = firstNonEmpty(seed.workspaceID, seed.accountID)
	account.GroupIDs, err = h.db.GetAccountGroupIDs(ctx, row.ID)
	if err != nil {
		return service.RecoverySnapshot{}, false
	}
	proxyURL, usable := h.store.ResolveUsableProxyForAccount(account)
	if !usable {
		return service.RecoverySnapshot{}, false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if !acquireAdaptivePermit(probeCtx, &h.importProbeActive, h.importProbeConcurrency) {
		return service.RecoverySnapshot{}, false
	}
	defer h.importProbeActive.Add(-1)
	query := h.queryImportRecoveryUsage
	if query == nil {
		query = proxy.QueryWhamUsage
	}
	usage, resp, err := query(probeCtx, account, proxyURL)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil || usage == nil || (resp != nil && resp.StatusCode != 200) {
		return service.RecoverySnapshot{}, false
	}
	plan := strings.ToLower(strings.TrimSpace(usage.PlanType))
	email, user := strings.ToLower(strings.TrimSpace(usage.Email)), strings.TrimSpace(usage.UserID)
	if plan == "" || plan == "unknown" || email == "" || user == "" ||
		(entry.identifier != "" && email != entry.identifier) || (entry.user != "" && user != entry.user) ||
		(seed.email != "" && !strings.EqualFold(email, seed.email)) || (seed.userID != "" && user != seed.userID) {
		return service.RecoverySnapshot{}, false
	}
	workspace := openaiidentity.NormalizeWorkspaceID(usage.AccountID)
	updates := map[string]any{"plan_type": plan, "email": email, "user_id": user}
	if override != "" {
		if workspace != override || !openaiidentity.ValidWebWorkspaceID(seed.workspaceID) {
			return service.RecoverySnapshot{}, false
		}
	} else {
		personalFree := plan == "free"
		if (!personalFree || workspace != "") && !openaiidentity.ValidWebWorkspaceID(workspace) ||
			!personalFree && ((entry.workspace != "" && entry.workspace != workspace) || (account.AccountID != "" && account.AccountID != workspace)) {
			return service.RecoverySnapshot{}, false
		}
		updates["workspace_id"], updates["account_id"], updates["codex_workspace_error"] = workspace, workspace, ""
		if workspace != seed.workspaceID {
			updates["workspace_name"] = ""
		}
	}
	snap, err := h.db.ConfirmImportedOAuthRecovery(ctx, row, updates)
	if err == nil {
		h.store.PublishImportedRecoveryObservation(row, snap, plan)
	}
	return snap, err == nil
}

// Called after successful writes and before scheduling ordinary background warmup.
// Missing/invalid notes do not change ordinary import behavior. Enrollment failures
// must not turn already committed imports into failures or trigger blind replay.
func (h *Handler) finishImportedRecovery(c *importRecoveryCollector) *importRecoverySummary {
	if c == nil {
		return nil
	}
	summary := &importRecoverySummary{Recognized: c.recognized}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// A later file may carry the only material for an earlier credential-identical
	// import. Attribute enrollment to that source, not to a borrowed note.
	for _, token := range c.duplicates {
		seed := importTokenSeed(token, nil)
		id, err := h.findOAuthIdentityDuplicate(ctx, seed, 0)
		if err != nil || id <= 0 {
			continue
		}
		row, err := h.db.GetAccountByID(ctx, id)
		if err == nil && importAccountCredentialFingerprint(row) == importTokenCredentialFingerprint(token, nil) {
			c.add(id, token)
		}
	}
	runtime := h.oauthGateway
	var currentStates map[int64]service.EnrollmentState
	if len(c.targets) != 0 && runtime != nil && !runtime.stopped.Load() && c.states != nil {
		currentStates, _ = runtime.app.EnrollmentStates()
	}
	detectCtx, stopDetect := context.WithTimeout(ctx, 20*time.Second)
	defer stopDetect()
	var guards errgroup.Group
	guards.SetLimit(4)
	var mu sync.Mutex
	inputs := []service.EnrollmentAccount{}
	for id, entry := range c.targets {
		if entry.conflicting {
			continue
		}
		guards.Go(func() error {
			row, err := h.db.GetAccountByIDIncludingDeleted(ctx, id)
			if err != nil || !row.Enabled || row.Status == "deleted" || row.Status == "disabled" ||
				sha256.Sum256([]byte(importAccountCredentialFingerprint(row))) != entry.fingerprint {
				return nil
			}
			if runtime == nil || runtime.stopped.Load() || c.states == nil {
				mu.Lock()
				summary.Failed++
				mu.Unlock()
				return nil
			}
			if state := currentStates[id]; state.Enabled && state == c.states[id] {
				mu.Lock()
				summary.AlreadyEnabled++
				mu.Unlock()
				return nil
			}
			snap, ok := h.detectImportedRecovery(detectCtx, row, entry)
			mu.Lock()
			defer mu.Unlock()
			if !ok {
				summary.Unverified++
				return nil
			}
			inputs = append(inputs, service.EnrollmentAccount{AccountID: id, CredentialVersion: service.RecoveryEnrollmentVersion(snap), Identifier: snap.Identifier, Password: entry.material.password, TOTPSecret: entry.material.totp})
			return nil
		})
	}
	_ = guards.Wait()
	// Enrollment is identifier-unique: do not let sibling workspace routes
	// reject the entire batch, including unrelated eligible accounts.
	counts := map[string]int{}
	for _, input := range inputs {
		counts[input.Identifier]++
	}
	unique := inputs[:0]
	for _, input := range inputs {
		if counts[input.Identifier] == 1 {
			unique = append(unique, input)
		}
	}
	inputs = unique
	summary.Skipped = max(0, summary.Recognized-len(inputs)-summary.Unverified-summary.Failed-summary.AlreadyEnabled)
	if len(inputs) == 0 {
		return summary
	}
	if runtime.stopped.Load() {
		summary.Failed += len(inputs)
		return summary
	}
	for i := range inputs {
		inputs[i].RecoveryEpoch = c.states[inputs[i].AccountID].Epoch
	}
	for start := 0; start < len(inputs); start += 100 {
		end := min(start+100, len(inputs))
		result, err := runtime.app.EnrollRecovery(ctx, service.EnrollmentInput{Accounts: inputs[start:end]})
		if err != nil {
			// A lost encrypted-store commit is not proof that registration failed.
			summary.Failed += len(inputs) - start
			break
		}
		summary.Enabled += result.Enabled
		summary.Queued += result.Queued
		summary.AlreadyEnabled += result.AlreadyEnabled
		summary.Skipped += result.Skipped
	}
	return summary
}
