package auth

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/codex2api/database"
)

func TestCanUseAeonRequiresCodexOptIn(t *testing.T) {
	for _, tc := range []struct {
		name, upstream, token, authMode, baseURL, apiKey string
		enabled, want                                    bool
	}{
		{name: "default off", token: "at"},
		{name: "legacy Codex OAuth opted in", token: "at", enabled: true, want: true},
		{name: "explicit Codex OAuth opted in", upstream: "codex", token: "at", enabled: true, want: true},
		{name: "no access token", upstream: "codex", enabled: true},
		{name: "agent identity", token: "at", authMode: CodexAuthModeAgentIdentity, enabled: true},
		{name: "relay upstream", upstream: UpstreamOpenAIResponses, token: "at", enabled: true},
		{name: "custom base URL", token: "at", baseURL: "https://relay.example", enabled: true},
		{name: "api key", token: "at", apiKey: "key", enabled: true},
		{name: "native Aeon", upstream: UpstreamAeon, token: "at", want: true},
		{name: "native Aeon without token", upstream: UpstreamAeon, enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acc := &Account{UpstreamType: tc.upstream, AccessToken: tc.token, CodexAuthMode: tc.authMode,
				BaseURL: tc.baseURL, APIKey: tc.apiKey, Aeon: AeonCredential{Enabled: tc.enabled}}
			if got := acc.CanUseAeon(); got != tc.want {
				t.Fatalf("CanUseAeon = %t, want %t", got, tc.want)
			}
			if got := acc.AeonConfig().AccessToken != ""; got != tc.want {
				t.Fatalf("AeonConfig has access token = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCodexASBOutboxUpdatesLiveRouting(t *testing.T) {
	ctx := context.Background()
	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "codex-asb.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	id, err := db.InsertAccountWithCredentials(ctx, "codex-asb", map[string]any{"access_token": "at"}, "")
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(db, nil, nil)
	t.Cleanup(store.Stop)
	if err := store.LoadAccountByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	acc := store.FindByID(id)
	if acc.CanUseAeon() {
		t.Fatal("new account unexpectedly usable by ASB")
	}
	for _, enabled := range []bool{true, false} {
		watermark, err := db.SchedulerOutboxHighWatermark(ctx)
		if err != nil {
			t.Fatal(err)
		}
		generation := store.routingGeneration.Load()
		// Write through the database to simulate a modification by another instance.
		if err := db.SetCodexASBEnabled(ctx, id, enabled); err != nil {
			t.Fatal(err)
		}
		cursor := &schedulerOutboxCursor{watermark: watermark, holes: make(map[int64]time.Time)}
		if err := store.consumeSchedulerOutbox(ctx, cursor); err != nil {
			t.Fatal(err)
		}
		if store.FindByID(id) != acc || acc.CanUseAeon() != enabled || store.routingGeneration.Load() <= generation {
			t.Fatalf("outbox did not update live routing in place (enabled = %t)", enabled)
		}
		if reason := apiKeyAccountConstraintReason(acc, nil, nil, nil, database.UpstreamChannelCodex, false); reason != "" {
			t.Fatalf("ordinary Codex channel unexpectedly blocked: %s", reason)
		}
	}
}
