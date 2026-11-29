package proxy

import (
	"net/http"
	"strings"
	"testing"
)

func TestUpstreamAccountErrorMessageKeepsKnownCodes(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"error":{"code":"account_deactivated"}}`, "account_deactivated"},
		{`{"response":{"status_details":{"error":{"code":"token_expired"}}}}`, "token_expired"},
		{`{"error":{"code":"arbitrary-value-not-for-display"}}`, "Unauthorized"},
	} {
		if got := upstreamAccountErrorMessage(http.StatusUnauthorized, []byte(tc.body)); !strings.HasSuffix(got, ": "+tc.want) {
			t.Errorf("body %s: got %q, want %q", tc.body, got, tc.want)
		}
	}
}
