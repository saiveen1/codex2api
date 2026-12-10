package proxy

// Codex Aeon 上游通道：把 codex-cloud-backend 的 aeon_child 线程协议
// （Prewarm / Attach / AddUserMessage / RespondServerRequest）适配成
// 一条标准 OpenAI Responses SSE 流，供既有 relay 管道消费。
//
// 关键设计取舍：
//   - 只在 relay 分派点插入，不改下游 Responses 管道；返回体与普通
//     Responses 上游完全同形，后面所有解析/记账/重试逻辑原样复用。
//   - 线程缓存（standby / chain / convThreads）是进程内状态。Aeon 会话
//     不能跨实例复用，多实例部署时各自持有各自线程即可，不引入外部存储。
//   - 先实现「单轮无工具」闭环：文本增量 + 用量 + 结束。工具调用分成
//     独立一层（parked turn），不混在最小闭环里，避免一开始就背上
//     跨请求的状态机复杂度。

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/security"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// ASB 方法名（gRPC-JSON over POST，单端点 + 信封）。
const (
	aeonMethodListModels = "/oaiproto.codex_app_server_backend.DiscoveryService/ListModels"
	aeonMethodRateLimits = "/oaiproto.codex_app_server_backend.DiscoveryService/ReadAccountRateLimits"
	aeonMethodPrewarm    = "/oaiproto.codex_app_server_backend.ThreadService/Prewarm"
	aeonMethodResume     = "/oaiproto.codex_app_server_backend.ThreadService/Resume"
	aeonMethodAttach     = "/oaiproto.codex_app_server_backend.ThreadService/Attach"
	aeonMethodAddMessage = "/oaiproto.codex_app_server_backend.ThreadService/AddUserMessage"
	aeonMethodRespond    = "/oaiproto.codex_app_server_backend.ThreadService/RespondServerRequest"
	aeonMethodInterrupt  = "/oaiproto.codex_app_server_backend.ThreadService/InterruptTurn"
	aeonMethodReadThread = "/oaiproto.codex_app_server_backend.ThreadService/ReadThread"
)

// AddUserMessage 的提交模式：3 = StartIfIdle（永不 steer 进正在跑的 turn）。
const aeonAddUserMessageStartIfIdle = 3
const aeonTurnTimeout = 75 * time.Second
const aeonMaxTextBytes = 1 << 20
const aeonUsageTailWindow = 200 * time.Millisecond

// AeonRPCError 保留上游错误语义，便于既有冷却/重试逻辑判断。
type AeonRPCError struct {
	Method     string
	Code       string
	HTTPStatus int
	Message    string
	Body       []byte
}

func (e *AeonRPCError) Error() string {
	if e == nil {
		return ""
	}
	if e.HTTPStatus > 0 {
		return fmt.Sprintf("ASB %s failed (HTTP %d): %s", e.Method, e.HTTPStatus, e.Message)
	}
	return fmt.Sprintf("ASB %s failed: %s", e.Method, e.Message)
}

// aeonHeaders 构造出站请求头。少任何一个上游会按未授权或错误产品线处理。
func aeonHeaders(cfg auth.AeonAccountConfig, accept string) http.Header {
	h := make(http.Header, 6)
	h.Set("Content-Type", "application/json")
	h.Set("Accept", accept)
	h.Set("Authorization", "Bearer "+cfg.AccessToken)
	h.Set("X-OpenAI-Product-Sku", auth.AeonProductSKU)
	h.Set("originator", cfg.Originator)
	h.Set("User-Agent", cfg.UserAgent)
	if cfg.AccountID != "" {
		h.Set("ChatGPT-Account-Id", cfg.AccountID)
	}
	return h
}

// aeonCallUnary 发一次 unary RPC 并解析 JSON 结果。
func aeonCallUnary(ctx context.Context, client *http.Client, cfg auth.AeonAccountConfig, method string, request any) (map[string]any, error) {
	return aeonSendUnary(ctx, client, cfg, method, request, nil)
}

func aeonSendUnary(ctx context.Context, client *http.Client, cfg auth.AeonAccountConfig, method string, request any, beforeSend func()) (map[string]any, error) {
	if client == nil {
		client = http.DefaultClient
	}
	payload, err := json.Marshal(map[string]any{"method": method, "request": request})
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(auth.AeonRPCTimeoutMS)*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, cfg.GRPCURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header = aeonHeaders(cfg, "application/json")
	if beforeSend != nil {
		if err := callCtx.Err(); err != nil {
			return nil, err
		}
		beforeSend() // From Do onward the server may have received the reply, even on error.
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}

	var parsed map[string]any
	_ = json.Unmarshal(raw, &parsed)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := gjson.GetBytes(raw, "message").String()
		if msg == "" {
			msg = gjson.GetBytes(raw, "detail").String()
		}
		if msg == "" {
			msg = gjson.GetBytes(raw, "error.message").String()
		}
		if msg == "" {
			msg = truncateAeon(string(raw), 300)
		}
		return nil, &AeonRPCError{Method: method, Code: gjson.GetBytes(raw, "code").String(), HTTPStatus: resp.StatusCode, Message: msg, Body: raw}
	}
	// RPC 级错误（HTTP 200 但信封带 code/message，且不含 thread/data）
	if parsed != nil {
		_, hasCode := parsed["code"]
		_, hasMsg := parsed["message"]
		_, hasThread := parsed["thread"]
		_, hasData := parsed["data"]
		if hasCode && hasMsg && !hasThread && !hasData {
			return nil, &AeonRPCError{
				Method:     method,
				Code:       fmt.Sprint(parsed["code"]),
				HTTPStatus: resp.StatusCode,
				Message:    fmt.Sprint(parsed["message"]),
				Body:       raw,
			}
		}
	}
	if parsed == nil {
		return nil, &AeonRPCError{Method: method, HTTPStatus: http.StatusBadGateway, Message: "invalid ASB JSON response"}
	}
	return parsed, nil
}

// truncaAeon 截断长文本，避免把整段响应塞进错误信息。
func truncateAeon(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max]
}

// Confirmation must come from an ASB response, never from the request.
func aeonConfirmedTier(value gjson.Result) string {
	if value.IsObject() {
		if tier := value.Get("string"); tier.Type == gjson.String {
			return normalizeAeonServiceTier(tier.Str)
		}
		if value.Get("null").Exists() {
			return "default"
		}
		return ""
	}
	if value.Type == gjson.String {
		return normalizeAeonServiceTier(value.Str)
	}
	return ""
}

type aeonPrewarmedThread struct {
	id            string
	confirmedTier string
}

// aeonPrewarm 开一个 ephemeral aeon_child 线程。
func aeonPrewarm(ctx context.Context, client *http.Client, cfg auth.AeonAccountConfig, model, tier string, dynamicTools []any) (aeonPrewarmedThread, error) {
	req := map[string]any{
		"ephemeral":                  true,
		"threadSource":               auth.AeonThreadSource,
		"model":                      model,
		"deferredEnvironment":        true,
		"enableTokenUsageProjection": true,
		"sandbox":                    auth.AeonDefaultSandbox,
		"approvalPolicy":             map[string]any{"string": auth.AeonApprovalNever},
		"config":                     map[string]any{"features": map[string]any{"flags": map[string]any{"apps": false}}},
	}
	if len(dynamicTools) > 0 {
		req["dynamicTools"] = map[string]any{"values": dynamicTools}
	}
	if tier != "" {
		req["serviceTier"] = map[string]string{"string": tier}
	}
	res, err := aeonCallUnary(ctx, client, cfg, aeonMethodPrewarm, req)
	if err != nil {
		return aeonPrewarmedThread{}, err
	}
	// map 必须重新序列化才能用 gjson 取；fmt.Sprint 给的是 map[...] 字面量，永远取不到。
	rawRes, _ := json.Marshal(res)
	threadID := gjson.GetBytes(rawRes, "thread.id").String()
	if threadID == "" {
		return aeonPrewarmedThread{}, &AeonRPCError{Method: aeonMethodPrewarm, Message: "Prewarm returned no thread.id"}
	}
	return aeonPrewarmedThread{id: threadID, confirmedTier: aeonConfirmedTier(gjson.GetBytes(rawRes, "serviceTier"))}, nil
}

// ---------- 线程池 ----------

type aeonStandby struct {
	key       string
	thread    aeonPrewarmedThread
	createdAt time.Time
}

// aeonSessionPool 是进程内的 standby 线程池。
// standby 线程 0 turns，保证不串话；取走即补一个。
type aeonSessionPool struct {
	mu        sync.Mutex
	standby   []aeonStandby
	inflight  map[string]bool
	replenish map[string]bool
}

var globalAeonPool = &aeonSessionPool{
	inflight:  map[string]bool{},
	replenish: map[string]bool{},
}

func aeonStandbyKey(cfg auth.AeonAccountConfig, model string, dynamicTools []any) string {
	// 线程的工具体系在 Prewarm 时就定死了，工具不同必须分开预热。
	sig, _ := json.Marshal(dynamicTools)
	key := strings.Join([]string{cfg.AccessToken, cfg.AccountID, cfg.GRPCURL, cfg.ProxyURL, model, string(sig)}, "\x00")
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func aeonTierStandbyKey(cfg auth.AeonAccountConfig, model, tier string, dynamicTools []any) string {
	return aeonStandbyKey(cfg, model, dynamicTools) + ":" + tier
}

// take 取一个可用 standby；没有就现开一个。
func (p *aeonSessionPool) take(ctx context.Context, client *http.Client, cfg auth.AeonAccountConfig, model, tier string, dynamicTools []any) (aeonPrewarmedThread, error) {
	key := aeonTierStandbyKey(cfg, model, tier, dynamicTools)

	p.mu.Lock()
	now := time.Now()
	kept := p.standby[:0]
	for _, s := range p.standby {
		if now.Sub(s.createdAt) < auth.AeonStandbyTTL {
			kept = append(kept, s)
		}
	}
	p.standby = kept
	for i, s := range p.standby {
		if s.key == key {
			p.standby = append(p.standby[:i], p.standby[i+1:]...)
			p.mu.Unlock()
			p.replenishAsync(client, cfg, model, tier, dynamicTools)
			return s.thread, nil
		}
	}
	p.mu.Unlock()

	thread, err := aeonPrewarm(ctx, client, cfg, model, tier, dynamicTools)
	if err != nil {
		return aeonPrewarmedThread{}, err
	}
	p.replenishAsync(client, cfg, model, tier, dynamicTools)
	return thread, nil
}

// replenishAsync 后台补一个 standby，失败静默（下次现开）。
func (p *aeonSessionPool) replenishAsync(client *http.Client, cfg auth.AeonAccountConfig, model, tier string, dynamicTools []any) {
	key := aeonTierStandbyKey(cfg, model, tier, dynamicTools)

	p.mu.Lock()
	if p.replenish[key] || len(p.standby)+len(p.replenish) >= auth.AeonMaxStandby {
		p.mu.Unlock()
		return
	}
	for _, s := range p.standby {
		if s.key == key {
			p.mu.Unlock()
			return
		}
	}
	p.replenish[key] = true
	p.mu.Unlock()

	go func() {
		defer func() {
			p.mu.Lock()
			delete(p.replenish, key)
			p.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(auth.AeonRPCTimeoutMS)*time.Millisecond)
		defer cancel()
		thread, err := aeonPrewarm(ctx, client, cfg, model, tier, dynamicTools)
		if err != nil {
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.standby) < auth.AeonMaxStandby {
			p.standby = append(p.standby, aeonStandby{key: key, thread: thread, createdAt: time.Now()})
		}
	}()
}

// ---------- 出站客户端 ----------

// aeonHTTPClient 返回该账号专用的 HTTP 客户端（复用既有代理传输构造）。
func aeonHTTPClient(cfg auth.AeonAccountConfig) (*http.Client, error) {
	transport := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	if strings.TrimSpace(cfg.ProxyURL) != "" {
		if err := auth.ConfigureTransportProxy(transport, cfg.ProxyURL, nil); err != nil {
			return nil, errors.New("aeon: invalid account proxy configuration")
		}
	}
	// Do not redirect a credential-bearing request away from its configured endpoint.
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}, nil
}

// ---------- 最小闭环：单轮文本 ----------

const aeonOverloadCode = "CODEX_ERROR_INFO_STRING_SERVER_OVERLOADED"

// Only an explicit upstream enum is evidence of overload; a timeout is not.
func aeonServerOverloaded(detail gjson.Result) bool {
	code := detail.Get("codexErrorInfo")
	if code.IsObject() {
		code = code.Get("string")
	}
	return code.String() == aeonOverloadCode
}

func aeonOverloadError() error {
	return &AeonRPCError{Method: aeonMethodAttach, Code: aeonOverloadCode, HTTPStatus: http.StatusServiceUnavailable, Message: "upstream model is at capacity"}
}

// AeonResponsesResult 是一次调用的结果，用于构造 Responses 响应体。
type AeonResponsesResult struct {
	Model             string
	Text              string
	ThreadID          string
	TurnID            string
	Usage             map[string]any
	StatusCode        int
	ActualServiceTier string
	// ToolCalls 是本次调用要求客户端执行的工具；非空时本轮以工具调用结束。
	ToolCalls     []aeonToolCallItem
	previousTurns map[aeonDigest]bool
	seenRequests  map[string]bool
	seenText      map[aeonDigest]aeonTextPrefix
}

// executeAeonSingleTurn 完成 Ping 到结束的整条链路：
//
//	take(standby|prewarm) → Attach(NDJSON) → AddUserMessage → 读流
//
// 返回完整文本与用量。工具调用的 parked turn 不在本函数内处理。
func executeAeonSingleTurn(ctx context.Context, client *http.Client, cfg auth.AeonAccountConfig, model, prompt string, dynamicTools []any, onText func()) (_ *AeonResponsesResult, turnErr error) {
	if strings.TrimSpace(prompt) == "" {
		return nil, errors.New("aeon: empty prompt")
	}
	values := []any{map[string]any{"text": map[string]any{"text": prompt}}}
	return executeAeonTurn(ctx, client, cfg, model, "", values, dynamicTools, nil, nil, onText)
}

func executeAeonTurn(ctx context.Context, client *http.Client, cfg auth.AeonAccountConfig, model, requestedTier string, values, dynamicTools []any, kinds map[string]aeonToolKind, resume *aeonResume, onText func()) (_ *AeonResponsesResult, turnErr error) {
	ctx, cancel := context.WithTimeout(ctx, aeonTurnTimeout)
	defer cancel()
	method := aeonMethodPrewarm
	admitted, bound := false, false
	frames, mismatches := 0, 0
	lastEvent := "none"
	defer func() {
		if turnErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if rpcErr, ok := turnErr.(*AeonRPCError); ok && rpcErr.Code == aeonOverloadCode && rpcErr.HTTPStatus == http.StatusServiceUnavailable {
				return
			}
			message := "ASB turn deadline exceeded"
			if method == aeonMethodAttach {
				message += fmt.Sprintf(" (admitted=%t bound=%t frames=%d mismatch=%d last=%s)", admitted, bound, frames, mismatches, lastEvent)
			}
			turnErr = &AeonRPCError{Method: method, HTTPStatus: http.StatusGatewayTimeout, Message: message}
		}
	}()
	chat := resume != nil && resume.chat
	if (resume == nil || chat) && len(values) == 0 {
		return nil, errors.New("aeon: empty input")
	}
	if strings.TrimSpace(model) == "" {
		model = cfg.DefaultModel
	}

	var threadID, turnID, actualTier string
	wireTier := aeonWireServiceTier(requestedTier)
	previousTurns := make(map[aeonDigest]bool)
	if resume != nil {
		maps.Copy(previousTurns, resume.park.completedTurns)
	}
	rememberOld := func(id string) bool {
		if id != "" {
			previousTurns[sha256.Sum256([]byte(id))] = true
		}
		return len(previousTurns) < aeonMaxChatTurns
	}
	if chat {
		method = aeonMethodResume
		threadID = resume.park.thread
		res, err := aeonCallUnary(ctx, client, cfg, method, map[string]any{"threadId": threadID, "wait": true, "sharedAccess": false})
		if err != nil {
			return nil, err
		}
		if thread, ok := res["thread"].(map[string]any); ok {
			if thread["id"] != nil && thread["id"] != threadID {
				return nil, &AeonRPCError{Method: method, HTTPStatus: 502, Message: "ASB resumed an unexpected thread"}
			}
			// Resume can include a snapshot. Every turn in it predates our AddUserMessage.
			turns := thread["turns"]
			if wrapper, ok := turns.(map[string]any); ok {
				turns = wrapper["values"]
			}
			if list, ok := turns.([]any); ok {
				for _, item := range list {
					turn, _ := item.(map[string]any)
					id, _ := turn["id"].(string)
					if !rememberOld(id) {
						return nil, errors.New("ASB conversation history limit reached")
					}
				}
			}
		}
	} else if resume != nil {
		threadID, turnID = resume.park.thread, resume.park.turn
		actualTier = resume.park.actualServiceTier // same running turn, not a new admission
	} else {
		thread, err := globalAeonPool.take(ctx, client, cfg, model, wireTier, dynamicTools)
		if err != nil {
			return nil, err
		}
		threadID, actualTier = thread.id, thread.confirmedTier
	}

	method = aeonMethodAttach
	// Bound Attach headers separately from the whole turn.
	attachCtx, attachCancel := context.WithCancel(ctx)
	defer attachCancel()

	type attachResult struct {
		resp *http.Response
		err  error
	}
	attachCh := make(chan attachResult)
	go func() {
		body, _ := json.Marshal(map[string]any{
			"method":  aeonMethodAttach,
			"request": map[string]any{"threadId": threadID},
		})
		req, reqErr := http.NewRequestWithContext(attachCtx, http.MethodPost, cfg.GRPCURL, bytes.NewReader(body))
		if reqErr != nil {
			select {
			case attachCh <- attachResult{err: reqErr}:
			case <-attachCtx.Done():
			}
			return
		}
		req.Header = aeonHeaders(cfg, "application/x-ndjson")
		resp, doErr := client.Do(req)
		select {
		case attachCh <- attachResult{resp: resp, err: doErr}:
		case <-attachCtx.Done():
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
		}
	}()

	var attachResp *http.Response
	select {
	case ar := <-attachCh:
		if ar.err != nil {
			return nil, ar.err
		}
		attachResp = ar.resp
	case <-time.After(time.Duration(auth.AeonAttachOpenMS) * time.Millisecond):
		attachCancel()
		return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: http.StatusGatewayTimeout, Message: "attach timed out opening stream"}
	case <-ctx.Done():
		attachCancel()
		return nil, ctx.Err()
	}
	defer func() { _ = attachResp.Body.Close() }()

	if attachResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(attachResp.Body, 4096))
		return nil, &AeonRPCError{
			Method:     aeonMethodAttach,
			HTTPStatus: attachResp.StatusCode,
			Message:    truncateAeon(string(raw), 300),
			Body:       raw,
		}
	}

	if ct := strings.TrimSpace(strings.SplitN(attachResp.Header.Get("Content-Type"), ";", 2)[0]); !strings.EqualFold(ct, "application/x-ndjson") {
		return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: http.StatusBadGateway, Message: "unexpected Attach content type"}
	}

	if resume != nil && !chat {
		method = aeonMethodRespond
		for i, a := range resume.answers {
			_, err := aeonSendUnary(ctx, client, cfg, method, map[string]any{
				"threadId": threadID, "requestId": resume.park.calls[i].request,
				"result": map[string]any{"dynamicToolCallResponse": map[string]any{
					"contentItems": map[string]any{"values": a.values}, "success": true,
				}},
			}, resume.slot.beginReply)
			if err != nil {
				return nil, err
			}
		}
	} else {
		method = aeonMethodAddMessage
		addReq := map[string]any{
			"threadId":            threadID,
			"clientUserMessageId": uuid.NewString(),
			"mode":                aeonAddUserMessageStartIfIdle,
			"model":               model,
			"effort":              "medium",
			"summary":             map[string]any{"string": "REASONING_SUMMARY_STRING_AUTO"},
			"input": map[string]any{
				"values": values,
			},
		}
		if wireTier != "" {
			addReq["serviceTier"] = map[string]string{"string": wireTier}
		} else if chat || aeonWireServiceTier(actualTier) != "" {
			// Resume keeps the thread's old tier; clear it for a default turn.
			// Also clear an unsolicited non-default Prewarm tier.
			addReq["serviceTier"] = map[string]any{"null": struct{}{}}
			actualTier = "" // clearing a tier is not confirmation
		}
		addRes, err := aeonCallUnary(ctx, client, cfg, aeonMethodAddMessage, addReq)
		if err != nil {
			return nil, err
		}
		// 同样：先把 map 序列化回 JSON 再取字段。
		rawAdd, _ := json.Marshal(addRes)
		if confirmed := aeonConfirmedTier(gjson.GetBytes(rawAdd, "turn.serviceTier")); confirmed != "" {
			actualTier = confirmed
		} else if confirmed := aeonConfirmedTier(gjson.GetBytes(rawAdd, "serviceTier")); confirmed != "" {
			actualTier = confirmed
		}
		turnID = gjson.GetBytes(rawAdd, "turn.id").String()
		if chat && turnID != "" && previousTurns[sha256.Sum256([]byte(turnID))] {
			return nil, &AeonRPCError{Method: method, HTTPStatus: 502, Message: "ASB returned an already completed turn ID"}
		}
		admission := gjson.GetBytes(rawAdd, "admissionOutcome")
		if value := admission.String(); admission.Exists() && value != "" && (!strings.HasSuffix(value, "ADMISSION_OUTCOME_STARTED") && !strings.HasSuffix(value, "ADMISSION_OUTCOME_DUPLICATE")) {
			message := "ASB did not admit the turn"
			switch admission.Type {
			case gjson.String:
				if len(value) <= 96 && strings.IndexFunc(value, func(r rune) bool { return (r < 'A' || r > 'Z') && r != '_' }) == -1 {
					message += " (" + value + ")"
				}
			case gjson.Number:
				if n, err := strconv.ParseInt(admission.Raw, 10, 32); err == nil {
					message += fmt.Sprintf(" (numeric admission outcome: %d)", n)
				}
			}
			return nil, &AeonRPCError{Method: aeonMethodAddMessage, HTTPStatus: http.StatusConflict, Message: message}
		}

		// Some admitted responses learn their turn ID from Attach's turnStarted.
		if turnID == "" && admission.String() == "" {
			return nil, &AeonRPCError{Method: aeonMethodAddMessage, HTTPStatus: http.StatusBadGateway, Message: "missing turn ID and admission outcome"}
		}

	}
	method = aeonMethodAttach
	admitted, bound = true, turnID != ""
	result := &AeonResponsesResult{Model: model, ThreadID: threadID, TurnID: turnID, StatusCode: http.StatusOK, ActualServiceTier: actualTier}
	result.previousTurns = previousTurns
	result.seenRequests = make(map[string]bool)
	result.seenText = make(map[aeonDigest]aeonTextPrefix)
	if resume != nil {
		maps.Copy(result.seenRequests, resume.park.seenRequests)
		maps.Copy(result.seenText, resume.park.seenText)
	}
	var items [][]byte
	itemIndexes := make(map[string]int)
	lastWasSnapshot := make(map[string]bool)
	textBytes := 0
	putText := func(itemID, value string, replace bool) bool {
		lastWasSnapshot[itemID] = replace
		index, found := itemIndexes[itemID]
		if !found {
			if len(items) >= 1024 {
				return false
			}
			index = len(items)
			itemIndexes[itemID] = index
			items = append(items, nil)
		}
		if replace {
			textBytes -= len(items[index])
			items[index] = nil
		}
		if textBytes+len(value) > aeonMaxTextBytes {
			return false
		}
		items[index] = append(items[index], value...)
		textBytes += len(value)
		if onText != nil {
			_, replay := result.seenText[sha256.Sum256([]byte(itemID))]
			if !replay {
				onText()
				onText = nil
			}
		}
		return true
	}
	finishText := func() error {
		if len(kinds) != 0 {
			for id, i := range itemIndexes {
				if resume != nil && !chat && len(resume.park.seenText) > 0 {
					_, anonymousPrefix := resume.park.seenText[sha256.Sum256(nil)]
					if id == "" || anonymousPrefix {
						return errors.New("ASB cannot identify text across a tool continuation")
					}
				}
				key := sha256.Sum256([]byte(id))
				full := items[i]
				if prior, ok := result.seenText[key]; ok {
					suffix, err := prior.suffix(id, full, lastWasSnapshot[id])
					if err != nil {
						return err
					}
					items[i] = suffix
				}
				result.seenText[key] = aeonTextPrefix{bytes: len(full), sum: sha256.Sum256(full)}
			}
			if len(result.seenText) > aeonMaxChainItems {
				return errors.New("ASB text item limit reached")
			}
		}
		result.Text = string(bytes.Join(items, nil))
		if result.Text != "" && onText != nil {
			onText()
			onText = nil
		}
		return nil
	}
	var parkTimer *time.Timer
	defer func() {
		if parkTimer != nil {
			parkTimer.Stop()
		}
	}()
	toolBytes := 0
	var usageTail *time.Timer
	defer func() {
		if usageTail != nil {
			usageTail.Stop()
		}
	}()
	stream := bufio.NewScanner(attachResp.Body)
	// Attach also carries echoed user messages; the assistant output limit is not a frame limit.
	frameBudget := max(security.MaxRequestBodySize, maxSSELineBytes)
	stream.Buffer(make([]byte, 16<<10), frameBudget)
	for stream.Scan() {
		notifRaw := bytes.TrimSpace(stream.Bytes())
		if len(notifRaw) == 0 {
			continue
		}
		frames++
		lastEvent = "other"
		if usageTail != nil && !gjson.GetBytes(notifRaw, "result.notification.threadTokenUsageUpdated").Exists() {
			continue
		}
		if !gjson.ValidBytes(notifRaw) {
			return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: http.StatusBadGateway, Message: "invalid ASB NDJSON frame"}
		}

		if sr := gjson.GetBytes(notifRaw, "result.serverRequest"); sr.Exists() {
			lastEvent = "serverRequest"
			if result.TurnID == "" {
				continue
			}
			tc := sr.Get("itemToolCall")
			params := tc.Get("params")
			if t := params.Get("threadId").String(); t != "" && t != threadID {
				continue
			}
			if id := params.Get("turnId").String(); (id != "" || resume != nil && tc.Exists()) && id != result.TurnID {
				mismatches++
				continue
			}
			if id := aeonRequestID(tc.Get("id")); result.seenRequests[id] {
				continue
			}
			call, ok := aeonParseToolCall(tc, kinds)
			if !ok {
				return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: http.StatusBadGateway, Message: "unsupported or malformed server request during ASB turn"}
			}
			toolBytes += len(call.Arguments)
			if len(result.seenRequests) >= aeonMaxChainCalls || toolBytes > aeonMaxTextBytes {
				return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: 502, Message: "ASB tool calls exceed the gateway limit"}
			}
			result.seenRequests[call.RequestID] = true
			result.ToolCalls = append(result.ToolCalls, call)
			if onText != nil {
				onText()
				onText = nil
			}
			// Park without waiting for turnCompleted. Allow a short window for sibling calls;
			// later calls can also arrive on the next Attach.
			if parkTimer == nil {
				parkTimer = time.AfterFunc(250*time.Millisecond, attachCancel)
			}
			continue
		}

		notif := gjson.GetBytes(notifRaw, "result.notification")
		if !notif.Exists() {
			// 流里也可能带 error 信封
			if e := gjson.GetBytes(notifRaw, "error.message"); e.Exists() {
				return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: http.StatusBadGateway, Message: "upstream Attach reported an error"}
			}
			continue
		}

		event := notif.Get("@keys.0").String()
		switch event {
		case "error", "turnStarted", "turnCompleted", "itemAgentMessageDelta", "itemCompleted", "threadTokenUsageUpdated", "itemStarted", "modelRerouted", "threadStarted":
			lastEvent = event
		}
		params := notif.Get(event + ".params")
		id := params.Get("turnId").String()
		if event == "turnStarted" || event == "turnCompleted" {
			id = params.Get("turn.id").String()
		}
		if t := params.Get("threadId").String(); t != "" && t != threadID {
			continue
		}
		if resume != nil && id == "" {
			continue
		}
		if chat && previousTurns[sha256.Sum256([]byte(id))] {
			mismatches++
			continue
		}
		if id != "" && result.TurnID != "" && id != result.TurnID {
			if event == "turnCompleted" && !rememberOld(id) {
				return nil, errors.New("ASB conversation history limit reached")
			}
			mismatches++
			continue
		}
		if result.TurnID == "" {
			if event == "turnStarted" && id != "" {
				result.TurnID = id
				bound = true
			} else if chat || event != "error" {
				// Do not let an old text or terminal event claim an unbound turn.
				continue
			}
		}
		if (event == "turnStarted" || event == "turnCompleted") && id != "" && id == result.TurnID {
			if confirmed := aeonConfirmedTier(params.Get("turn.serviceTier")); confirmed != "" {
				result.ActualServiceTier = confirmed
			}
		}
		switch event {
		case "error":
			if id != "" && bound && aeonServerOverloaded(params.Get("error")) {
				return nil, aeonOverloadError()
			}
			if !params.Get("willRetry").Bool() {
				return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: http.StatusBadGateway, Message: "upstream turn reported an error"}
			}
		case "itemAgentMessageDelta":
			if delta := params.Get("delta").String(); delta != "" && !putText(params.Get("itemId").String(), delta, false) {
				return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: http.StatusBadGateway, Message: "ASB text output exceeded the gateway limit"}
			}
		case "itemCompleted":
			item := params.Get("item.agentMessage")
			if final := item.Get("text"); final.Type == gjson.String && !putText(item.Get("id").String(), final.String(), true) {
				return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: http.StatusBadGateway, Message: "ASB text output exceeded the gateway limit"}
			}
		case "threadTokenUsageUpdated":
			last := params.Get("tokenUsage.last")
			if !last.IsObject() || (usageTail != nil && id != result.TurnID) {
				continue
			}
			input, output := last.Get("inputTokens").Int(), last.Get("outputTokens").Int()
			total := last.Get("totalTokens").Int()
			if total == 0 {
				total = input + output
			}
			result.Usage = map[string]any{
				"input_tokens":          input,
				"output_tokens":         output,
				"input_tokens_details":  map[string]any{"cached_tokens": last.Get("cachedInputTokens").Int()},
				"output_tokens_details": map[string]any{"reasoning_tokens": last.Get("reasoningOutputTokens").Int()},
				"total_tokens":          total,
			}
			if usageTail != nil {
				return result, nil
			}
		case "turnCompleted":
			if len(result.ToolCalls) > 0 {
				return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: 502, Message: "ASB completed with unanswered tool calls"}
			}
			turn := params.Get("turn")
			if id != "" && bound && aeonServerOverloaded(turn.Get("error")) {
				return nil, aeonOverloadError()
			}
			status := turn.Get("status").String()
			if !turn.IsObject() || turn.Get("error").IsObject() || (status != "" && !strings.HasSuffix(status, "TURN_STATUS_COMPLETED")) {
				return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: http.StatusBadGateway, Message: "upstream turn did not complete"}
			}
			if id != "" {
				result.TurnID = id
			}
			if err := finishText(); err != nil {
				return nil, err
			}
			if result.Text == "" && len(result.ToolCalls) == 0 {
				return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: http.StatusBadGateway, Message: "ASB completed without text"}
			}
			if result.Usage != nil {
				return result, nil
			}
			// A completed turn may still have a trailing usage update on Attach.
			usageTail = time.AfterFunc(aeonUsageTailWindow, attachCancel)
		}
	}
	if usageTail != nil {
		return result, nil
	}
	if len(result.ToolCalls) > 0 && ctx.Err() == nil && (stream.Err() == nil || attachCtx.Err() == context.Canceled) {
		if err := finishText(); err != nil {
			return nil, err
		}
		return result, nil
	}
	if err := stream.Err(); err != nil {
		message := "ASB Attach stream read failed"
		if errors.Is(err, bufio.ErrTooLong) {
			message = fmt.Sprintf("ASB Attach frame exceeded the gateway budget (%d bytes)", frameBudget)
		}
		return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: http.StatusBadGateway, Message: message}
	}
	return nil, &AeonRPCError{Method: aeonMethodAttach, HTTPStatus: http.StatusBadGateway, Message: "stream ended before turnCompleted"}
}
