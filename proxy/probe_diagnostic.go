package proxy

import (
	"github.com/codex2api/database"
)

// AnnotateProbeFailure uses the probe's own observations, not a simulated client
// request. In particular 598 is a log status, not an observed HTTP response.
func AnnotateProbeFailure(in *database.UsageLogInput, observedHTTP int, transportErr error, code, typ string, uaKnown bool) {
	if in.StatusCode < 400 && in.ErrorMessage == "" && in.UpstreamErrorKind == "" {
		return
	}
	e := diagnosticEvent{
		RequestID: in.RequestID, UpstreamRequestID: diagnosticID(in.UpstreamRequestID),
		Endpoint: diagnosticEndpoint(in.Endpoint), Event: "internal_probe", Outcome: "failure", OutcomeStatus: in.StatusCode,
		Stream: in.Stream, Websocket: in.ViaWebsocket, DurationMs: int64(in.DurationMs), AccountID: in.AccountID, CaptureStatus: "partial",
	}
	e.UpstreamUAState = (userAgentSnapshot{upstream: in.UpstreamUserAgent, upstreamKnown: uaKnown}).upstreamState()
	e.Stage = "upstream_http"
	e.Attempt.RequestBytes = -1
	e.Attempt.HTTPStatus = observedHTTP
	e.Error = diagnosticError{Detail: "classified", Source: "upstream_http", Code: diagnosticErrorCode(code), Type: diagnosticErrorCode(typ), MessageClass: diagnosticMessageClass(in.ErrorMessage), MessagePresent: in.ErrorMessage != ""}
	switch {
	case observedHTTP == 0:
		e.Stage, e.Error.Source, e.Attempt.HTTPStatus = "upstream_transport", "transport", 0
		e.Attempt.Transport = diagnosticFailureTransport(transportErr)
		e.Summary = "upstream_transport · " + e.Attempt.Transport + " (no upstream HTTP response observed)"
	case in.StatusCode >= 200 && in.StatusCode < 300:
		e.Stage, e.Error.Source = "upstream_stream", "upstream_stream"
	}
	if in.UpstreamErrorKind == "" {
		in.UpstreamErrorKind = e.Stage
	}
	e.Kind = in.UpstreamErrorKind
	in.DiagnosticContext = encodeDiagnosticEvent(e)
}
