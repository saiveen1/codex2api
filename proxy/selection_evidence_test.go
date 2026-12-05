package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const selectionEvidenceIngress = `{"reasoning":{"effort":"low"},"tools":[{"type":"web_search"}],"input":"PRIVATE_SELECTION_INGRESS"}`

func newSelectionEvidenceTestContext() (*gin.Context, *auth.Account) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	attachUpstreamTrace(c, nil)
	c.Set(diagnosticAdmittedBodyKey, []byte(selectionEvidenceIngress))
	setIngressRequestBodyIfAbsent(c, []byte(`{"reasoning":{"effort":"xhigh"}}`))
	setRawRequestBody(c, []byte(`{"reasoning":{"effort":"high"},"input":"PRIVATE_SELECTION_ADAPTER"}`))
	return c, &auth.Account{DBID: 17}
}

func TestCodexSelectionFailureCapturesIngressAndSubmittedTransport(t *testing.T) {
	const submitted = `{"reasoning":{"effort":"minimal"},"tools":[{"type":"web_search"},{"type":"function","name":"PRIVATE_SELECTION_FUNCTION"}],"input":"PRIVATE_SELECTION_SUBMITTED"}`
	const body = `{"error":{"code":"server_error","message":"PRIVATE_SELECTION_PROVIDER_MESSAGE"}}`
	for _, tc := range []struct {
		protocol, encoding, capture, stage string
		outcomeStatus, upstreamStatus      int
		ws                                 bool
	}{
		{"http", "identity", "decoded_transport", "upstream_http", http.StatusServiceUnavailable, http.StatusServiceUnavailable, false},
		{"websocket", "websocket", "websocket_frame", "upstream_stream", http.StatusServiceUnavailable, 0, true},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			c, account := newSelectionEvidenceTestContext()
			setCodexSelectionAttempt(c, account, 1, auth.AccountSelectionFresh, "/v1/responses", "gpt-5.5", true)
			ctx := c.Request.Context()
			if tc.ws {
				beginUpstreamTrace(ctx, account, "", true)(&http.Response{StatusCode: http.StatusOK})
				frame := []byte(submitted)
				RecordDiagnosticWebsocketRequest(ctx, frame)
				clear(frame) // no raw frame alias may survive send-site observation
				outcome := classifyResponseFailedOutcome([]byte(`{"type":"response.failed","response":{"status_code":503,` + body[1:] + `}`))
				noteCodexSelectionStreamFailure(c, outcome, http.StatusOK, nil, true)
			} else {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://upstream.invalid/", strings.NewReader(submitted))
				if err != nil {
					t.Fatal(err)
				}
				client := &http.Client{Transport: diagnosticRoundTripper(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					got, err := io.ReadAll(req.Body)
					if err != nil || string(got) != submitted {
						t.Fatalf("diagnostic capture consumed or changed the live HTTP body: err=%v", err)
					}
					return &http.Response{StatusCode: tc.upstreamStatus, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}
				resp, err := doTracedUpstreamRequest(client, req, account, "")
				if err != nil {
					t.Fatal(err)
				}
				errBody, readErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				noteCodexSelectionHTTPFailure(c, resp.StatusCode, errBody, readErr, false)
			}
			failure := currentCodexSelectionAttempt(c).failure
			row := &database.UsageLogInput{
				RequestID: failure.RequestID, AccountID: account.ID(), AttemptIndex: 1,
				StatusCode: tc.outcomeStatus, Stream: true, ViaWebsocket: tc.ws, TotalTokens: 12,
				ResponseTiming: &database.UsageResponseTiming{FirstFrameMs: 4},
				ErrorMessage:   "PRIVATE_SELECTION_PROVIDER_MESSAGE",
			}
			// Another same-account round cannot replace the previously observed failure.
			beginUpstreamTrace(ctx, account, "", true)(nil)
			RecordDiagnosticWebsocketRequest(ctx, []byte(`{"reasoning":{"effort":"medium"}}`))
			applyCodexSelectionUsage(c, row)
			d := gjson.Parse(row.DiagnosticContext)
			if d.Get("stage").String() != tc.stage || d.Get("request.reasoning_effort").String() != "low" || d.Get("request.tool_types.web_search").Int() != 1 ||
				d.Get("attempt.index").Int() != 1 || d.Get("attempt.protocol").String() != tc.protocol || d.Get("attempt.request_capture").String() != tc.capture ||
				d.Get("attempt.request_encoding").String() != tc.encoding || d.Get("attempt.request_bytes").Int() != int64(len(submitted)) ||
				d.Get("attempt.request.reasoning_effort").String() != "minimal" || d.Get("attempt.request.tool_types.function").Int() != 1 ||
				d.Get("attempt.http_status").Int() != int64(tc.upstreamStatus) || d.Get("error.code").String() != "server_error" {
				t.Fatalf("wrong evidence for original failed round: %s", row.DiagnosticContext)
			}
			if row.TotalTokens != 12 || d.Get("response_timing.first_frame_ms").Int() != 4 || strings.Contains(row.DiagnosticContext+row.ErrorMessage, "PRIVATE_SELECTION_") {
				t.Fatalf("usage, timing, or redaction changed: %+v", row)
			}
		})
	}
}

func TestCodexSelectionFailureOmitsUnboundOutboundEvidence(t *testing.T) {
	for _, name := range []string{"no_attempt", "pre_selection_same_account", "post_selection_other_account", "websocket_adapter_input", "stale_websocket_writer", "hidden_round", "only_normal_usage_observed"} {
		t.Run(name, func(t *testing.T) {
			c, account := newSelectionEvidenceTestContext()
			const stale = `{"reasoning":{"effort":"high"}}`
			if name == "pre_selection_same_account" || name == "only_normal_usage_observed" {
				beginUpstreamTrace(c.Request.Context(), account, "", true)(nil)
				RecordDiagnosticWebsocketRequest(c.Request.Context(), []byte(stale))
			}
			if name == "stale_websocket_writer" {
				setCodexSelectionAttempt(c, account, 1, auth.AccountSelectionFresh, "/v1/responses", "gpt-5.5", true)
			}
			oldCtx := c.Request.Context()
			if name == "stale_websocket_writer" {
				beginUpstreamTrace(oldCtx, account, "", true)(nil)
			}
			(&Handler{}).finishCodexSelectionAttempt(c, true)
			setCodexSelectionAttempt(c, account, 2, auth.AccountSelectionFresh, "/v1/responses", "gpt-5.5", true)
			ctx := c.Request.Context()
			switch name {
			case "post_selection_other_account":
				beginUpstreamTrace(ctx, &auth.Account{DBID: 99}, "", true)(nil)
				RecordDiagnosticWebsocketRequest(ctx, []byte(stale))
			case "websocket_adapter_input":
				beginUpstreamTrace(ctx, account, "", true)(nil)
				noteDiagnosticDispatch(ctx, nil, io.EOF, int64(len(stale)), []byte(stale))
			case "stale_websocket_writer":
				beginUpstreamTrace(ctx, account, "", true)(nil)
				RecordDiagnosticWebsocketRequest(oldCtx, []byte(stale))
			case "hidden_round":
				beginUpstreamTrace(ctx, account, "", true)(nil)
				RecordDiagnosticWebsocketRequest(ctx, []byte(`{"reasoning":{"effort":"medium"}}`))
				hidden := &database.UsageLogInput{AccountID: account.ID(), HiddenContinuationRound: true, DiagnosticContext: `{"schema":2}`}
				snapshotUpstreamTrace(ctx).apply(hidden)
				applyCodexSelectionUsage(c, hidden)
				if hidden.DiagnosticContext != `{"schema":2}` {
					t.Fatal("hidden usage was overwritten by selection evidence")
				}
				beginUpstreamTrace(ctx, account, "", true)(nil)
				RecordDiagnosticWebsocketRequest(ctx, []byte(stale))
			}
			if name != "only_normal_usage_observed" {
				noteCodexSelectionRequestError(c, io.EOF, "transport", true)
				failure := currentCodexSelectionAttempt(c).failure
				if failure.Request == nil || failure.Request.ReasoningEffort != "low" || failure.Attempt.Request != nil || failure.Attempt.RequestCapture != "" || failure.Attempt.RequestBytes != -1 {
					t.Fatalf("unattributed shape in selection failure: %+v", failure)
				}
			}
			row := &database.UsageLogInput{AccountID: account.ID(), AttemptIndex: 2, StatusCode: logStatusUpstreamStreamBreak}
			populateUpstreamTrace(c, row)
			logUsageDiagnostic(c, row)
			applyCodexSelectionUsage(c, row)
			d := gjson.Parse(row.DiagnosticContext)
			if d.Get("attempt.request").Exists() || d.Get("attempt.request_capture").Exists() || d.Get("request.reasoning_effort").String() != "low" ||
				((name == "pre_selection_same_account" || name == "only_normal_usage_observed" || name == "hidden_round") && row.TraceAttemptIndex != 0) {
				t.Fatalf("normal row inherited unrelated or unsent outbound evidence: %s", row.DiagnosticContext)
			}
		})
	}
}

func TestCodexSelectionFailureDoesNotUseMutableIngressFallback(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	setRawRequestBody(c, []byte(selectionEvidenceIngress))
	setCodexSelectionAttempt(c, &auth.Account{DBID: 17}, 1, auth.AccountSelectionFresh, "/v1/responses", "gpt-5.5", false)
	noteCodexSelectionFailure(c, http.StatusServiceUnavailable, "proxy_unavailable", false)
	failure := currentCodexSelectionAttempt(c).failure
	if failure.Request == nil || failure.Request.Inspection != "unavailable" || failure.Attempt.Request != nil {
		t.Fatalf("unobserved ingress or upstream request was guessed: %+v", failure)
	}
}

func TestTracedHTTPRequestCaptureKeepsOriginalRoundWhileReadingShape(t *testing.T) {
	c, account := newSelectionEvidenceTestContext()
	setCodexSelectionAttempt(c, account, 1, auth.AccountSelectionFresh, "/v1/responses", "gpt-5.5", false)
	ctx := c.Request.Context()
	beginUpstreamTrace(ctx, account, "", false)(nil)
	old := bindDiagnosticAttempt(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://upstream.invalid/", strings.NewReader(selectionEvidenceIngress))
	if err != nil {
		t.Fatal(err)
	}
	getBody := req.GetBody
	req.GetBody = func() (io.ReadCloser, error) {
		// Stand in for a later round becoming current while the diagnostic reader
		// is obtaining an independent copy of the HTTP request body.
		beginUpstreamTrace(ctx, account, "", false)(nil)
		return getBody()
	}
	noteDiagnosticHTTPRequest(req)
	if current := snapshotUpstreamTrace(ctx).Diagnostic; current.Index != 2 || current.Request != nil {
		t.Fatalf("shape leaked into another round: %+v", current)
	}
	bound := old.Value(diagnosticBoundAttemptKey{}).(*upstreamTraceAttempt)
	if bound.diagnostic.Request == nil || bound.diagnostic.Request.ReasoningEffort != "low" {
		t.Fatal("body was not captured for the HTTP round that supplied it")
	}
}
