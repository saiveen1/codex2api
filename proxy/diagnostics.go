package proxy

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/codex2api/api"
	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

type diagnosticPromptCache struct {
	Source                 string `json:"source"`
	InboundBodyKey         bool   `json:"inbound_body_key"`
	OutboundObserved       bool   `json:"outbound_observed"`
	OutboundKeyFingerprint string `json:"outbound_key_fingerprint,omitempty"`
	HeaderName             string `json:"header_name,omitempty"`
}

type diagnosticAttempt struct {
	Index           int                     `json:"index"`
	HTTPStatus      int                     `json:"http_status,omitempty"`
	Transport       string                  `json:"transport,omitempty"`
	WSBusy          *wsBusyAcquireError     `json:"ws_busy,omitempty"`
	Protocol        string                  `json:"protocol,omitempty"`
	RequestEncoding string                  `json:"request_encoding,omitempty"`
	RequestCapture  string                  `json:"request_capture,omitempty"`
	RequestBytes    int64                   `json:"request_bytes"`
	Request         *diagnosticRequestShape `json:"request,omitempty"`
	PromptCache     *diagnosticPromptCache  `json:"prompt_cache,omitempty"`
	Error           diagnosticError         `json:"error"`
}

type diagnosticEvent struct {
	Schema            int                     `json:"schema"`
	Time              string                  `json:"time"`
	Event             string                  `json:"event"`
	Stage             string                  `json:"stage"`
	Summary           string                  `json:"summary,omitempty"`
	CaptureStatus     string                  `json:"capture_status,omitempty"`
	RequestID         string                  `json:"request_id"`
	ParentRequestID   string                  `json:"parent_request_id,omitempty"`
	UpstreamRequestID string                  `json:"upstream_request_id,omitempty"`
	AccountID         int64                   `json:"account_id,omitempty"`
	ProxyID           int64                   `json:"proxy_id,omitempty"`
	APIKeyID          int64                   `json:"api_key_id,omitempty"`
	Endpoint          string                  `json:"endpoint,omitempty"`
	Method            string                  `json:"method,omitempty"`
	RouteMatch        string                  `json:"route_match,omitempty"`
	RouteShape        string                  `json:"route_shape,omitempty"`
	RouteFingerprint  string                  `json:"route_fingerprint,omitempty"`
	UpstreamUAState   string                  `json:"upstream_ua_state,omitempty"`
	ModelFingerprint  string                  `json:"model_fingerprint,omitempty"`
	Attempt           diagnosticAttempt       `json:"attempt"`
	UsageAttempt      int                     `json:"usage_attempt,omitempty"`
	RetryScheduled    bool                    `json:"retry_scheduled"`
	HTTPStatus        int                     `json:"downstream_http_status,omitempty"`
	OutcomeStatus     int                     `json:"outcome_status,omitempty"`
	Outcome           string                  `json:"outcome,omitempty"`
	Kind              string                  `json:"kind,omitempty"`
	Stream            bool                    `json:"stream"`
	Websocket         bool                    `json:"websocket"`
	DurationMs        int64                   `json:"duration_ms"`
	FirstTokenMs      int                     `json:"first_token_ms,omitempty"`
	Request           *diagnosticRequestShape `json:"request,omitempty"`
	Error             diagnosticError         `json:"error"`
	Decision          *dispatchDecision       `json:"decision,omitempty"`

	ResponseTiming *database.UsageResponseTiming `json:"response_timing,omitempty"`
}

var diagnosticIDPattern = regexp.MustCompile(`^(?:[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}|req_[a-fA-F0-9]{8,64})$`)

func diagnosticID(s string) string {
	if s == "" || diagnosticIDPattern.MatchString(s) {
		return s
	}
	return "sha256:" + diagnosticFingerprint(s)
}

func diagnosticEndpoint(s string) string {
	for _, known := range []string{"/responses/compact", "/responses/input_tokens", "/chat/completions", "/messages/count_tokens", "/images/generations", "/images/edits", "/videos/generations", "/videos/edits", "/videos/extensions", "/responses", "/messages", "/realtime", "/alpha/search", "/models", "/live"} {
		if s == known || s == "/v1"+known || s == "/backend-api/codex"+known {
			return known
		}
	}
	return "other"
}

const (
	diagnosticRouteMatched   = "matched"
	diagnosticRouteUnmatched = "unmatched"
)

// AccessLogMethod never writes an arbitrary, client-controlled method token.
func AccessLogMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	default:
		return "OTHER"
	}
}

// AccessLogRoute uses only the registered template or a redacted unmatched shape.
func AccessLogRoute(c *gin.Context) string {
	if route := c.FullPath(); route != "" {
		return route
	}
	return safeUnmatchedRouteShape(c.Request.URL.Path)
}

func safeUnmatchedRouteShape(path string) string {
	// These common unsupported endpoints are safe only as exact literals.
	switch path {
	case "/v1/usage", "/v1/.env":
		return path
	}
	// Only literal, slash-delimited gateway prefixes may survive redaction.
	// The list is ordered with children before their parents.
	prefix := ""
	for _, known := range []string{
		"/backend-api/codex/responses", "/backend-api/codex/models", "/backend-api/codex",
		"/v1/chat/completions", "/v1/responses", "/v1/messages", "/v1/images/jobs", "/v1/images", "/v1/videos", "/v1/models", "/v1/realtime", "/v1/live", "/v1",
		"/v1beta/models", "/v1beta", "/chat/completions", "/responses", "/messages", "/images", "/videos", "/models", "/realtime", "/live",
		"/api/admin", "/api", "/admin", "/key-usage", "/image-studio", "/account-portal",
	} {
		if path == known || (strings.HasPrefix(path, known) && path[len(known)] == '/') {
			prefix = known
			break
		}
	}
	remaining := path[len(prefix):]
	if remaining == "" {
		if prefix == "" {
			return "/"
		}
		return prefix
	}
	remaining = strings.TrimPrefix(remaining, "/")
	shape := prefix
	for i := 0; ; i++ {
		if i == 6 {
			if remaining == "billing" || strings.HasSuffix(remaining, "/billing") {
				return shape + "/*/billing"
			}
			return shape + "/*"
		}
		segment, tail, more := strings.Cut(remaining, "/")
		shape += "/"
		if segment == "billing" && !more {
			shape += "billing"
		} else if segment != "" {
			shape += ":segment"
		}
		if !more {
			return shape
		}
		remaining = tail
	}
}

// A process-local key groups repeated paths without exposing a digest that can
// be used to guess low-entropy path segments offline. Query data is never input.
var diagnosticRouteKey = []byte(rand.Text())

func populateDiagnosticRoute(c *gin.Context, e *diagnosticEvent) {
	e.Method = AccessLogMethod(c.Request.Method)
	if route := c.FullPath(); route != "" {
		e.RouteMatch, e.RouteShape = diagnosticRouteMatched, route
		return
	}
	e.RouteMatch = diagnosticRouteUnmatched
	path := c.Request.URL.Path
	e.RouteShape = safeUnmatchedRouteShape(path)
	if e.RouteShape != path || strings.Contains(e.RouteShape, ":segment") {
		mac := hmac.New(sha256.New, diagnosticRouteKey)
		_, _ = io.WriteString(mac, path)
		e.RouteFingerprint = hex.EncodeToString(mac.Sum(nil)[:12])
	}
}

func populateTerminalDiagnosticRoute(c *gin.Context, e *diagnosticEvent) {
	populateDiagnosticRoute(c, e)
	if e.RouteMatch == diagnosticRouteUnmatched {
		e.Endpoint = e.RouteShape
		return
	}
	e.Endpoint = diagnosticEndpoint(e.RouteShape)
	if e.Endpoint == "other" {
		// Some registered wildcard routes have a known, static alias.
		e.Endpoint = diagnosticEndpoint(c.Request.URL.Path)
		if e.Endpoint == "other" {
			e.Endpoint = e.RouteShape
		}
	}
}

// GatewayRequestID is sourced from the server trace, not an HTTP header. A
// multiplexed WebSocket turn uses its connection's ID in the access log.
func GatewayRequestID(c *gin.Context) string {
	if a := upstreamTraceFromContext(c.Request.Context()); a != nil {
		if a.parentRequestID != "" {
			return a.parentRequestID
		}
		return a.requestID
	}
	return ""
}

func diagnosticBase(ctx context.Context, event, stage string) diagnosticEvent {
	s := snapshotUpstreamTrace(ctx)
	return diagnosticEvent{Schema: 2, Time: time.Now().UTC().Format(time.RFC3339Nano), Event: event, Stage: stage,
		RequestID: s.RequestID, ParentRequestID: diagnosticID(s.ParentRequestID), UpstreamRequestID: diagnosticID(s.UpstreamRequestID), AccountID: s.accountID, ProxyID: s.Proxy.ID,
		Attempt: s.Diagnostic, Error: diagnosticError{Detail: "unavailable"}}
}

func diagnosticTransportKind(err error) string {
	switch {
	case wsBusyEvidence(err) != nil:
		return upstreamErrorKindWsBusyAcquire
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "eof"
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "dns"
	}
	var cert *tls.CertificateVerificationError
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &cert) || errors.As(err, &unknown) {
		return "tls"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	return "transport"
}

// Called after dispatch, never reads the live request/response streams.
func noteDiagnosticDispatch(ctx context.Context, resp *http.Response, err error, requestBytes int64, body []byte) {
	a := upstreamTraceFromContext(ctx)
	if a == nil {
		return
	}
	failed := err != nil || (resp != nil && resp.StatusCode >= 400)
	upstreamStatus, upstreamBody, structured := continuousRetryHTTPErrorDetails(err)
	var shape *diagnosticRequestShape
	if body != nil {
		shape = summarizeDiagnosticRequest(body)
	}
	a.mu.Lock()
	if a.current != nil {
		if a.current.diagnostic.Request == nil && shape != nil {
			a.current.diagnostic.RequestBytes = requestBytes
			a.current.diagnostic.Request = shape
			a.current.diagnostic.RequestEncoding = "identity"
			a.current.diagnostic.RequestCapture = "adapter_input"
		}
		if structured {
			a.current.diagnostic.HTTPStatus = upstreamStatus
			a.current.diagnostic.Error = summarizeDiagnosticError(upstreamBody)
			a.current.diagnostic.Error.Source = "upstream_handshake"
		} else if err != nil {
			a.current.diagnostic.Transport = diagnosticTransportKind(err)
			a.current.diagnostic.WSBusy = wsBusyEvidence(err)
		}
	}
	if failed {
		a.diagnosticFailed = true
	}
	a.mu.Unlock()
	if !failed {
		return
	}
	e := diagnosticBase(ctx, "upstream_attempt", "upstream_http")
	if err != nil && !structured {
		e.Stage = "upstream_transport"
		e.Kind = diagnosticTransportKind(err)
	}
	writeDiagnosticEvent(e)
}

func noteDiagnosticHTTPDispatch(req *http.Request, resp *http.Response, err error) {
	if snapshotUpstreamTrace(req.Context()).Diagnostic.Request == nil {
		noteDiagnosticHTTPRequest(req)
	}
	noteDiagnosticDispatch(req.Context(), resp, err, req.ContentLength, nil)
}

func noteDiagnosticErrorBody(ctx context.Context, body []byte) {
	noteDiagnosticErrorEvidence(ctx, body, "upstream_http", nil)
}

func diagnosticIngress(c *gin.Context) *diagnosticRequestShape {
	body := diagnosticAdmittedBody(c)
	if body == nil && c.FullPath() == "" {
		// Early errors can precede route-level admission. Do not substitute a
		// mutable model adapter body for an unavailable client request.
		body, _ = rawRequestBodyFromContext(c)
	}
	if body != nil {
		return summarizeDiagnosticRequest(body)
	}
	return &diagnosticRequestShape{Bytes: int(c.Request.ContentLength), Inspection: "unavailable"}
}

func logUsageDiagnostic(c *gin.Context, input *database.UsageLogInput) {
	if c == nil || c.Request == nil || input == nil {
		return
	}
	a := upstreamTraceFromContext(c.Request.Context())
	if a == nil {
		return
	}
	failed := input.StatusCode >= 400 || input.ErrorMessage != "" || input.UpstreamErrorKind != ""
	a.mu.Lock()
	previousFailure := a.diagnosticFailed
	a.diagnosticUsageLogged = true
	if failed {
		a.diagnosticFailed = true
	}
	currentAttempt := 0
	var promptCache *diagnosticPromptCache
	currentAccount := int64(0)
	if a.current != nil {
		currentAttempt, currentAccount = a.current.diagnostic.Index, a.current.accountID
		if !input.HiddenContinuationRound && input.TraceAttemptIndex == currentAttempt && currentAccount == input.AccountID {
			promptCache = a.current.diagnostic.PromptCache
		}
	}
	if !input.IsRetryAttempt && input.TraceAttemptIndex == currentAttempt {
		a.diagnosticOutcome = input.StatusCode
		a.diagnosticFinal = "success"
		if failed {
			a.diagnosticFinal = "failure"
		}
	}
	a.mu.Unlock()
	if !failed && !previousFailure {
		if input.HiddenContinuationRound && input.DiagnosticContext != "" {
			var held diagnosticEvent
			if json.Unmarshal([]byte(input.DiagnosticContext), &held) == nil {
				promptCache = held.Attempt.PromptCache
			}
		}
		if input.ResponseTiming != nil || promptCache != nil {
			input.DiagnosticContext = encodeUsageResponseTiming(input.ResponseTiming, "", promptCache)
		}
		return
	}
	e := diagnosticBase(c.Request.Context(), "attempt_outcome", "upstream_response")
	// Continuation snapshots and account switches must not inherit the latest attempt.
	var held diagnosticEvent
	if input.DiagnosticContext != "" && json.Unmarshal([]byte(input.DiagnosticContext), &held) == nil && held.Schema == 2 && held.RequestID == input.RequestID && held.AccountID == input.AccountID && held.Attempt.Index == input.TraceAttemptIndex {
		e.Attempt, e.AccountID = held.Attempt, held.AccountID
	}
	if input.TraceAttemptIndex != e.Attempt.Index || input.AccountID != e.AccountID {
		e.Attempt = diagnosticAttempt{Index: input.TraceAttemptIndex, HTTPStatus: input.TraceHTTPStatus, RequestBytes: -1}
	}
	e.RequestID = input.RequestID
	if input.ParentRequestID != "" {
		e.ParentRequestID = diagnosticID(input.ParentRequestID)
	}
	e.UpstreamRequestID = diagnosticID(input.UpstreamRequestID)
	e.AccountID, e.ProxyID, e.APIKeyID = input.AccountID, input.UpstreamProxyID, input.APIKeyID
	e.Endpoint = diagnosticEndpoint(input.Endpoint)
	if c.FullPath() != "" {
		populateDiagnosticRoute(c, &e)
	}
	// Hidden rounds and detached snapshots may not carry an audited UA that
	// belongs to that row; leave the state absent rather than guessing.
	if !input.HiddenContinuationRound && input.RequestID == a.requestID && input.TraceAttemptIndex == currentAttempt && input.AccountID == currentAccount {
		if ua, state := requestDiagnosticUpstreamUA(c, e); ua == input.UpstreamUserAgent && (state != "not_observed" || !input.UserAgentOverridden) {
			e.UpstreamUAState = state
		}
	}
	e.ModelFingerprint = diagnosticFingerprint(input.Model)
	e.UsageAttempt, e.RetryScheduled = input.AttemptIndex, input.IsRetryAttempt
	e.HTTPStatus, e.OutcomeStatus = c.Writer.Status(), input.StatusCode
	e.Kind = diagnosticErrorCode(input.UpstreamErrorKind)
	e.Stream, e.Websocket = input.Stream, input.ViaWebsocket
	e.DurationMs, e.FirstTokenMs = int64(input.DurationMs), input.FirstTokenMs
	e.ResponseTiming = input.ResponseTiming
	e.Request = diagnosticIngress(c)
	e.Error = e.Attempt.Error
	if e.Error.Detail == "" || e.Error.Detail == "unavailable" {
		e.Error = summarizeDiagnosticError([]byte(input.ErrorMessage))
		e.Error.Source = "usage_fallback"
		if code, _, ok := strings.Cut(input.ErrorMessage, " · "); ok && diagnosticErrorCode(code) != "other" {
			e.Error.Code = diagnosticErrorCode(code)
		}
	}
	switch {
	case input.UpstreamErrorKind == "continue_thinking_error":
		e.Stage = "continuation"
	case e.Attempt.Transport != "" && e.Attempt.HTTPStatus == 0:
		e.Stage = "upstream_transport"
	case e.Error.Source == "upstream_stream":
		e.Stage = "upstream_stream"
	case e.Attempt.HTTPStatus >= 400:
		e.Stage = "upstream_http"
	case input.Stream || input.ViaWebsocket:
		e.Stage = "upstream_stream"
	case input.AccountID == 0:
		e.Stage = "local"
	}
	e.Outcome = "success"
	if failed {
		e.Outcome = "failure"
	}
	saveDiagnosticUsageContext(input, e)
}

type diagnosticResponseWriter struct {
	gin.ResponseWriter
	errorBody []byte
	overflow  bool
	request   *gin.Context
}

func (w *diagnosticResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *diagnosticResponseWriter) capture(p []byte) {
	if w.Status() < 400 || w.overflow {
		return
	}
	if len(w.errorBody)+len(p) > diagnosticErrorLimit && (w.request == nil || promptArchiveFromContext(w.request.Request.Context()) == nil) {
		w.errorBody = nil
		w.overflow = true
		return
	}
	w.errorBody = append(w.errorBody, p...)
}
func (w *diagnosticResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.capture(p[:n])
	return n, err
}
func (w *diagnosticResponseWriter) WriteString(s string) (int, error) {
	n, err := w.ResponseWriter.WriteString(s)
	w.capture([]byte(s[:n]))
	return n, err
}

// RequestDiagnosticMiddleware precedes body limits and rate limiting. Only
// gateway API paths are eligible for usage rows; generic scans only get an access log.
func RequestDiagnosticMiddleware(store *auth.Store, databases ...*database.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		apiPath := strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/v1beta/") ||
			strings.HasPrefix(path, "/backend-api/codex/") || diagnosticEndpoint(path) != "other"
		if !apiPath && c.FullPath() == "" {
			switch path {
			case "/v1", "/v1beta", "/backend-api/codex":
				apiPath = true
			}
		}
		if apiPath {
			attachUpstreamTrace(c, store)
			if len(databases) > 0 {
				a := upstreamTraceFromContext(c.Request.Context())
				a.diagnosticDB = databases[0]
			}
			defer beginRequestDiagnostic(c)()
		}
		c.Next()
	}
}

func beginRequestDiagnostic(c *gin.Context) func() {
	if c.GetBool("diagnostic_active") {
		return func() {}
	}
	c.Set("diagnostic_active", true)
	writer := &diagnosticResponseWriter{ResponseWriter: c.Writer, request: c}
	c.Writer = writer
	return func() {
		if recovered := recover(); recovered != nil {
			e := diagnosticBase(c.Request.Context(), "request_end", "panic")
			populateTerminalDiagnosticRoute(c, &e)
			e.Outcome, e.OutcomeStatus = "failure", http.StatusInternalServerError
			e.HTTPStatus = http.StatusInternalServerError
			if c.Writer.Written() {
				e.HTTPStatus = c.Writer.Status()
			}
			if a := upstreamTraceFromContext(c.Request.Context()); a != nil {
				e.DurationMs = time.Since(a.started).Milliseconds()
			}
			c.Set(AccessLogStatusContextKey, e.OutcomeStatus)
			finishFailureArchive(c, true)
			recordTerminalDiagnostic(c, e)
			panic(recovered)
		}
		finishRequestDiagnostic(c, writer.errorBody, writer.overflow)
	}
}

func finishRequestDiagnostic(c *gin.Context, errorBody []byte, overflow bool) {
	if c == nil || c.Request == nil {
		return
	}
	a := upstreamTraceFromContext(c.Request.Context())
	if a == nil {
		finishFailureArchive(c, requestArchiveFailed(c, c.Writer.Status()))
		return
	}
	a.mu.Lock()
	failed, outcome, started, final := a.diagnosticFailed, a.diagnosticOutcome, a.started, a.diagnosticFinal
	decision, dispatchStream := a.dispatchDecision, a.dispatchStream
	a.mu.Unlock()
	status := c.Writer.Status()
	capture := failureCapture(c)
	archiveFailed := requestArchiveFailed(c, status)
	if !failed && status < 400 && decision == nil && (capture == nil || !archiveFailed || capture.supplementalStatus.Load() >= 400) {
		finishFailureArchive(c, archiveFailed)
		return
	}
	e := diagnosticBase(c.Request.Context(), "request_end", "completion")
	populateTerminalDiagnosticRoute(c, &e)
	e.HTTPStatus, e.OutcomeStatus = status, outcome
	e.DurationMs = time.Since(started).Milliseconds()
	if e.RouteMatch == diagnosticRouteMatched {
		e.Request = diagnosticIngress(c)
	}
	e.Error = summarizeDiagnosticError(errorBody)
	e.Error.Source = "downstream_response"
	if e.Request != nil {
		e.Stream = e.Request.Stream
	}
	e.Websocket = e.Attempt.Protocol == "websocket"
	if e.Attempt.Error.Source != "" {
		e.Error = e.Attempt.Error
	} else if status >= 400 && !overflow && errorBody != nil {
		e.Error.ArchiveDigest, e.Error.ArchiveStatus = archivePromptBody(c.Request.Context(), "error_raw", errorBody)
	}
	if overflow && e.Error.Source == "downstream_response" {
		e.Error.Detail = "size_limit"
	}
	if status >= 400 {
		e.OutcomeStatus = status
		if e.Attempt.HTTPStatus >= 400 {
			e.Stage = "upstream_http"
		} else if e.Attempt.Transport != "" {
			e.Stage = "upstream_transport"
		} else if e.Error.Source == "upstream_stream" {
			e.Stage = "upstream_stream"
		} else {
			e.Stage = "local_or_gateway"
		}
	}
	e.Outcome = final
	if e.Outcome == "" {
		e.Outcome = "unknown"
	}
	if status >= 400 {
		e.Outcome = "failure"
	}
	if e.Error.Type == "authentication_error" {
		e.Stage = "authentication"
	}
	if decision != nil {
		e.Decision, e.Stream, e.APIKeyID = decision, dispatchStream, requestAPIKeyID(c)
		e.Stage, e.Outcome = "dispatch", "failure"
		if e.AccountID == 0 {
			e.AccountID = decision.SelectedAccountID
		}
		if status < 400 {
			e.OutcomeStatus = decision.status
		}
		if !decision.Attempted && e.Attempt.Error.Source == "" {
			e.Error.Source = "gateway_dispatch"
			e.Error.Code = decision.Reason
			e.Error.Detail = "classified"
		}
	}
	if status == http.StatusNotFound && e.RouteMatch == diagnosticRouteUnmatched {
		e.Stage = "route_not_found"
	}
	if capture != nil && archiveFailed {
		e.Outcome = "failure"
		if e.OutcomeStatus < 400 {
			e.OutcomeStatus = http.StatusBadGateway
			if reported := c.GetInt(AccessLogStatusContextKey); reported >= 400 {
				e.OutcomeStatus = reported
			} else if c.Request.Context().Err() != nil {
				e.OutcomeStatus = logStatusClientClosed
			}
		}
		if terminal, observed := capture.delivery(); terminal == "failure" && observed.ArchiveDigest != "" && e.Error.ArchiveDigest == "" {
			e.Error = observed
		}
	}
	finishFailureArchive(c, archiveFailed)
	recordTerminalDiagnostic(c, e)
}

func noteDiagnosticWSError(c *gin.Context, err *api.APIError) {
	if err == nil || c == nil || c.Request == nil {
		return
	}
	a := upstreamTraceFromContext(c.Request.Context())
	if a == nil {
		return
	}
	a.mu.Lock()
	a.diagnosticFailed = true
	a.diagnosticFinal = "failure"
	a.diagnosticOutcome = api.HTTPStatusCode(err.Code)
	a.mu.Unlock()
	e := diagnosticBase(c.Request.Context(), "websocket_error", "websocket_local_or_gateway")
	populateTerminalDiagnosticRoute(c, &e)
	e.Websocket, e.Outcome, e.OutcomeStatus = true, "failure", api.HTTPStatusCode(err.Code)
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"code": string(err.Code), "type": string(err.Type)}})
	e.Error = summarizeDiagnosticError(body)
	e.Error.Source = "websocket_gateway"
	e.Error.BodyFormat, e.Error.BodyBytes, e.Error.BodyFingerprint = "api_error", 0, ""
	e.Error.MessagePresent, e.Error.MessageBytes = err.Message != "", len(err.Message)
	e.Error.MessageClass = diagnosticMessageClass(err.Message)
	e.Error.Fingerprint = diagnosticFingerprint(string(err.Code) + "\x00" + err.Message)
	if terminal, observed := failureCapture(c).delivery(); terminal == "failure" {
		e.Error.ArchiveDigest, e.Error.ArchiveStatus = observed.ArchiveDigest, observed.ArchiveStatus
	}
	e.Error.EvidenceTruncated = err.Details != nil
	e.Request = diagnosticIngress(c)
	recordTerminalDiagnostic(c, e)
}

// Legacy logs keep their format but no longer dump arbitrary structured bodies.
func diagnosticLegacyBody(body []byte, limit int) string {
	if len(body) > limit {
		return `{"detail":"size_limit"} ... [truncated]`
	}
	if len(strings.TrimSpace(string(body))) > 0 && !json.Valid(body) {
		return "[non-JSON upstream body omitted]"
	}
	data, _ := json.Marshal(summarizeDiagnosticError(body))
	return string(data)
}
