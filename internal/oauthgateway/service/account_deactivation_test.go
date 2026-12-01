package service

import (
	"testing"

	"github.com/codex2api/internal/oauthgateway/upstream"
)

func TestTerminalAccountDeactivation(t *testing.T) {
	for _, tc := range []struct {
		state, source, cause string
		want                 bool
	}{
		{"blocked", "upstream_login", "account_deactivated", true},
		{"failed", "upstream_login", "account_deactivated", true},
		{"needs_review", "upstream_login", "account_deactivated", false},
		{"blocked", "gateway_auth", "account_deactivated", false},
		{"failed", "upstream_login", "refresh_token_invalidated", false},
	} {
		batch := upstream.Batch{Items: []upstream.BatchItem{{State: tc.state, Error: &upstream.Error{Code: "oauth_failed", Source: tc.source, Evidence: &upstream.FailureEvidence{HTTPStatus: 403, UpstreamCode: tc.cause}}}}}
		if terminalAccountDeactivation(batch) != tc.want {
			t.Fatalf("unexpected classification: %+v", tc)
		}
	}
}
