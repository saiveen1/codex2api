package proxy

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

func TestChatGPTWebCompletedImageConsumesCachedQuota(t *testing.T) {
	f := newWebFixture(t, nil)
	reset := time.Now().Add(time.Hour).UnixNano()
	webAdmissionSQL(t, f, `UPDATE chatgpt_web_account_states SET image_quota_remaining=1,quota_reset_at=? WHERE account_id=?`, reset, f.account.ID())
	before, err := f.db.GetChatGPTWebAccountState(t.Context(), f.account.ID())
	if err != nil {
		t.Fatal(err)
	}
	const body = `{"prompt":"square"}`
	if first := f.request(t, "/v1/images/generations", body, "last-image"); first.Code != http.StatusOK {
		t.Fatal(first.Body.String())
	}
	after, err := f.db.GetChatGPTWebAccountState(t.Context(), f.account.ID())
	if err != nil || after.ImageQuotaRemaining == nil || *after.ImageQuotaRemaining != 0 || after.Status != "quota_exhausted" || !after.ObservedAt.Equal(*before.ObservedAt) {
		t.Fatalf("expected zero with unchanged observation time: %+v, %v", after, err)
	}
	checks := f.checks.Load()
	if next := f.request(t, "/v1/images/generations", body, "next-image"); next.Code != http.StatusServiceUnavailable || f.calls.Load() != 1 || f.checks.Load() != checks {
		t.Fatalf("dispatched after zero: %s", next.Body.String())
	}
}

func TestChatGPTWebTextOnlyPausesImagesWithoutReplay(t *testing.T) {
	f := newWebFixture(t, func(w http.ResponseWriter, _ *http.Request, _ chatGPTWebRequest) {
		enc := json.NewEncoder(w)
		_ = enc.Encode(chatGPTWebEvent{Type: "stage", Stage: "submitted", ConversationID: "conv"})
		_ = enc.Encode(chatGPTWebEvent{Type: "error", Code: "upstream_text_reply", HTTPStatus: 400})
	})
	other := readyWebSchedulingAccount(t, f, webAdmissionGroup(t, f, "text-only reserve"), nil)
	r := f.request(t, "/v1/images/generations", `{"prompt":"square"}`, "once")
	if r.Code != 400 || gjson.Get(r.Body.String(), "error.code").String() != "upstream_text_reply" || f.calls.Load() != 1 {
		t.Fatalf("submitted request was replayed: %s", r.Body.String())
	}
	s, err := f.db.GetChatGPTWebAccountState(t.Context(), f.account.ID())
	if err != nil || s.Status != "unverified" || s.LastCheckErrorCode != "upstream_text_reply" || s.ImageQuotaRemaining == nil || *s.ImageQuotaRemaining != 10 {
		t.Fatalf("image readiness not invalidated: %+v, %v", s, err)
	}
	now := time.Now()
	if chatGPTWebStateReady(*s, "generate", now) || !chatGPTWebStateReady(*s, "chat", now) {
		t.Fatal("image-only failure affected the wrong readiness")
	}
	token, workspace, _, expired, _ := f.account.ChatGPTWebIdentity()
	proxyURL, _ := f.handler.store.ResolveChatGPTWebProxy(f.account)
	if chatGPTWebAutoCheckNeeded(s, "generate", token, workspace, proxyURL, expired, now) || !chatGPTWebAutoCheckNeeded(s, "generate", token, workspace, proxyURL, expired, now.Add(3*time.Minute)) {
		t.Fatal("expected bounded cooldown before the next quota check")
	}
	takeWebSchedulingAccount(t, f, f.key, 0, other.ID())()
}

func TestChatGPTWebSafeFailureSwitchesAccountOnce(t *testing.T) {
	for _, tc := range []struct {
		name, code                   string
		fence, proof, unknown, retry bool
	}{
		{name: "proven pre-submit quota", code: "quota_exhausted", proof: true, retry: true},
		{name: "legacy without proof", code: "quota_exhausted"},
		{name: "after fence", code: "quota_exhausted", fence: true, proof: true},
		{name: "ambiguous submission", code: "submission_unknown", proof: true, unknown: true},
		{name: "explicit refusal", code: "content_policy_violation", proof: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWebFixture(t, func(w http.ResponseWriter, _ *http.Request, req chatGPTWebRequest) {
				if strings.HasSuffix(req.ExecutionID, "-alt") {
					writeWebFixtureSuccess(w)
					return
				}
				enc := json.NewEncoder(w)
				if tc.fence {
					_ = enc.Encode(chatGPTWebEvent{Type: "stage", Stage: "submitting"})
				}
				_ = enc.Encode(chatGPTWebEvent{Type: "error", Stage: "preparing", Code: tc.code, HTTPStatus: 429, NotSubmitted: tc.proof, ResultUnknown: tc.unknown})
			})
			other := readyWebSchedulingAccount(t, f, webAdmissionGroup(t, f, "retry reserve"), nil)
			f.alternateAccountID.Store(other.ID())
			limits := f.key.Limits
			limits.ModelRequestLimits = []database.APIKeyModelRequestLimit{{ID: "web-image", Model: "gpt-image-2", Window: "week", MaxRequests: 1, Timezone: "UTC", ResetWeekday: 1, ResetTime: "00:00"}}
			webAdmissionKey(t, f, nil, limits)
			const body = `{"model":"gpt-image-2","prompt":"square","stream":true}`
			r := f.request(t, "/v1/images/generations", body, "same-request")
			if !tc.retry {
				if f.calls.Load() != 1 || !strings.Contains(r.Body.String(), tc.code) {
					t.Fatalf("unsafe repeat or lost error: %s", r.Body.String())
				}
				return
			}
			if f.calls.Load() != 2 || !strings.Contains(r.Body.String(), "event: image_generation.completed") || strings.Contains(r.Body.String(), "event: error") || !strings.Contains(r.Body.String(), `-alt"`) {
				t.Fatalf("missing alternate image: %s", r.Body.String())
			}
			execs, err := f.db.ListChatGPTWebExecutions(t.Context(), 0, 3)
			if err != nil || len(execs) != 2 || execs[0].AccountID != other.ID() || execs[0].Stage != "completed" || execs[1].AccountID != f.account.ID() || execs[1].Stage != "failed" {
				t.Fatalf("incorrect execution history: %+v, %v", execs, err)
			}
			replay := f.request(t, "/v1/images/generations", body, "same-request")
			if replay.Code != http.StatusConflict || f.calls.Load() != 2 {
				t.Fatalf("replay generated another image: %s", replay.Body.String())
			}
			usage, err := f.db.GetAPIKeyModelRequestUsage(t.Context(), f.key.ID, f.key.Limits.ModelRequestLimits, time.Now())
			if err != nil || len(usage) != 1 || usage[0].Used != 1 {
				t.Fatalf("alternate should share one logical Key request: %+v, %v", usage, err)
			}
			f.db.FlushUsageLogs()
			conn, err := sql.Open("sqlite", f.dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			var count, retryFailures int
			if err := conn.QueryRow(`SELECT count(*), SUM(CASE WHEN status_code=429 AND attempt_index=1 AND is_retry_attempt THEN 1 WHEN status_code=200 AND attempt_index=2 AND NOT is_retry_attempt THEN 1 ELSE 0 END) FROM usage_logs WHERE channel='chatgpt_web'`).Scan(&count, &retryFailures); err != nil || count != 2 || retryFailures != 2 {
				t.Fatalf("unexpected usage markers: %d/%d, %v", retryFailures, count, err)
			}
		})
	}
}
