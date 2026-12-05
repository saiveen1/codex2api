package proxy

import (
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

func TestInternalProbeFailureEvidence(t *testing.T) {
	for _, tc := range []struct {
		status    int
		msg       string
		err       error
		stage, ua string
		known     bool
	}{
		{598, "private text", fmt.Errorf("private endpoint: %w", io.EOF), "upstream_transport", "not_observed", false},
		{200, "private text", nil, "upstream_stream", "explicit_empty", true},
		{598, "private text", nil, "upstream_http", "not_observed", false},
		{429, "private text", nil, "upstream_http", "observed", true},
		{200, "", nil, "", "", false},
	} {
		in := database.UsageLogInput{StatusCode: tc.status, ErrorMessage: tc.msg, RequestID: "probe-id"}
		if tc.ua == "observed" {
			in.UpstreamUserAgent = "probe/1"
		}
		observedHTTP := tc.status
		if tc.err != nil {
			observedHTTP = 0
		}
		AnnotateProbeFailure(&in, observedHTTP, tc.err, "private-secret", "", tc.known)
		j := gjson.Parse(in.DiagnosticContext)
		if j.Get("stage").String() != tc.stage || j.Get("upstream_ua_state").String() != tc.ua || strings.Contains(in.DiagnosticContext, "private") {
			t.Fatalf("status %d: %s", tc.status, in.DiagnosticContext)
		}
		if tc.err != nil && (j.Get("attempt.http_status").Exists() || j.Get("attempt.transport").String() != "eof") {
			t.Fatalf("fabricated HTTP status or missing EOF: %s", in.DiagnosticContext)
		}
		if tc.stage != "" && j.Get("request_id").String() != in.RequestID {
			t.Fatal("lost probe request ID")
		}
	}
}
