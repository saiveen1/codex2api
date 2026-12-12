package proxy

// Aeon 通道的 relay 入口：把 OpenAI Responses 请求体翻成 ASB 提示词，
// 跑一次单轮，再把结果包成标准 Responses SSE 响应体。
//
// 这个文件只做「形状转换」。协议本身在 aeon_upstream.go。
// 之所以包成 *http.Response 返回，是为了与 ExecuteOpenAIResponsesRequest
// 完全同形——后面的解析、记账、重试、冷却全部原样复用，不需要碰下游管道。

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/codex2api/auth"
	"github.com/tidwall/gjson"
)

// aeonPromptFromResponses 把 Responses 请求体摊成一段纯文本提示词。
//
// 最小闭环不实现多角色/工具协议：把 instructions + input 里的文本按顺序
// 拼起来，图片与工具项忽略。这样单轮问答立刻可用，工具循环留给下一层。
func aeonPromptFromResponses(body []byte) (model, prompt string, stream bool) {
	model = gjson.GetBytes(body, "model").String()
	stream = gjson.GetBytes(body, "stream").Bool()

	var sb strings.Builder
	if instr := strings.TrimSpace(gjson.GetBytes(body, "instructions").String()); instr != "" {
		sb.WriteString(instr)
		sb.WriteString("\n\n")
	}

	// input 可以是字符串，也可以是 item 数组。
	switch input := gjson.GetBytes(body, "input"); {
	case !input.Exists():
		// 没有 input 就留空，由调用方报错
	case input.Type == gjson.String:
		sb.WriteString(input.String())
	default:
		for _, item := range input.Array() {
			itemType := item.Get("type").String()
			switch itemType {
			case "message", "":
				role := item.Get("role").String()
				content := item.Get("content")
				text := aeonExtractContentText(content)
				if text == "" {
					continue
				}
				if sb.Len() > 0 {
					sb.WriteString("\n\n")
				}
				if role != "" && role != "user" {
					sb.WriteString("[" + role + "]\n")
				}
				sb.WriteString(text)
			case "function_call_output", "custom_tool_call_output":
				// 工具结果拼在末尾，保持模型能看到上下文
				if out := aeonExtractContentText(item.Get("output")); out != "" {
					sb.WriteString("\n\n[tool result]\n")
					sb.WriteString(out)
				}
			default:
				// reasoning / image 等项跳过
			}
		}
	}

	return model, strings.TrimSpace(sb.String()), stream
}

// aeonExtractContentText 从 Responses 的 content 里抽纯文本。
// content 既可能是字符串，也可能是 [{type:"input_text", text:"..."}] 数组。
func aeonExtractContentText(content gjson.Result) string {
	if !content.Exists() {
		return ""
	}
	if content.Type == gjson.String {
		return content.String()
	}
	var sb strings.Builder
	for _, part := range content.Array() {
		if t := part.Get("text").String(); t != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(t)
			continue
		}
		if s := part.String(); s != "" && part.Type == gjson.String {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(s)
		}
	}
	return sb.String()
}

// Output items retain both assistant text and client calls. Names and types
// come from the declaration on the original turn, not from a continuation body.
func aeonOutputItems(result *AeonResponsesResult, responseID string, _ []byte) []any {
	items := make([]any, 0, len(result.ToolCalls)+1)
	if result.Text != "" || len(result.ToolCalls) == 0 {
		items = append(items, map[string]any{"type": "message", "id": "msg_" + responseID, "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": result.Text, "annotations": []any{}}}})
	}
	for _, c := range result.ToolCalls {
		obj := map[string]any{"type": "function_call", "id": "fc_" + c.CallID, "call_id": c.CallID, "name": c.Name, "status": "completed"}
		if c.Custom {
			obj["type"] = "custom_tool_call"
			obj["id"] = "ctc_" + c.CallID
			obj["input"] = c.Arguments
		} else {
			obj["arguments"] = c.Arguments
		}
		if c.Namespace != "" {
			obj["namespace"] = c.Namespace
		}
		items = append(items, obj)
	}
	return items
}

// aeonResponsesJSON 构造非流式的 Responses 响应体。
func aeonResponsesJSON(result *AeonResponsesResult, responseID string, requestBody []byte) []byte {
	created := time.Now().Unix()
	payload := map[string]any{
		"id":         responseID,
		"object":     "response",
		"created_at": created,
		"model":      result.Model,
		"status":     "completed",
		"output":     aeonOutputItems(result, responseID, requestBody),
	}
	if result.Usage != nil {
		payload["usage"] = result.Usage
	}
	if result.ActualServiceTier != "" {
		payload["service_tier"] = result.ActualServiceTier
	}
	result.noteStorage(payload)
	out, _ := json.Marshal(payload)
	return out
}

// aeonResponsesSSE also exercises terminal-only streams (e.g. a tool request).
func aeonResponsesSSE(result *AeonResponsesResult, responseID string, _ []byte) []byte {
	var sb strings.Builder
	s := aeonLiveStream{id: responseID, w: &sb}
	if s.finish(result) != nil {
		return nil
	}
	return []byte(sb.String())
}

func (s *aeonLiveStream) finish(result *AeonResponsesResult) error {
	s.start(result)
	if s.body != nil {
		s.body.actual.Store(result.ActualServiceTier)
	}
	emit := s.emit
	items := aeonOutputItems(result, s.id, nil)
	for i, item := range items {
		obj := item.(map[string]any)
		id := obj["id"]
		emitItem := func(event string, fields map[string]any) {
			fields["type"] = event
			fields["output_index"] = i
			fields["item_id"] = id
			emit(event, fields)
		}
		started := mergeAeonMap(obj, map[string]any{"status": "in_progress"})
		if obj["type"] == "message" {
			if len(result.Text) < s.textBytes {
				return fmt.Errorf("ASB final text disagrees with streamed text")
			}
			if s.textBytes < len(result.Text) {
				if err := s.delta(result, result.Text[s.textBytes:]); err != nil {
					return err
				}
			}
			emitItem("response.output_text.done", map[string]any{"content_index": 0, "text": result.Text})
			emitItem("response.content_part.done", map[string]any{"content_index": 0, "part": obj["content"].([]any)[0]})
		} else {
			field, event := "arguments", "response.function_call_arguments"
			if obj["type"] == "custom_tool_call" {
				field, event = "input", "response.custom_tool_call_input"
			}
			started[field] = ""
			emitItem("response.output_item.added", map[string]any{"item": started})
			emitItem(event+".delta", map[string]any{"delta": obj[field]})
			emitItem(event+".done", map[string]any{field: obj[field], "name": obj["name"]})
		}
		emitItem("response.output_item.done", map[string]any{"item": obj})
	}
	completed := mergeAeonMap(s.base, map[string]any{
		"status": "completed",
		"output": items,
	})
	if result.Usage != nil {
		completed["usage"] = result.Usage
	}
	if result.ActualServiceTier != "" {
		completed["service_tier"] = result.ActualServiceTier
	}
	result.noteStorage(completed)
	emit("response.completed", map[string]any{"type": "response.completed", "response": completed})
	if s.err != nil {
		return s.err
	}
	_, err := io.WriteString(s.w, "data: [DONE]\n\n")
	return err
}

func (r *AeonResponsesResult) noteStorage(fields map[string]any) {
	if r.chatStoreFull {
		fields["store"] = false
		fields["metadata"] = map[string]string{"asb_continuation": "not_saved_capacity"}
	}
}

func mergeAeonMap(a, b map[string]any) map[string]any {
	out := make(map[string]any, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func aeonBadRequest(err error) (*http.Response, error) {
	return aeonErrorResponse(&AeonRPCError{Method: "/Request", HTTPStatus: http.StatusBadRequest, Message: err.Error()})
}

// No SSE has been sent yet; the relay consumes HTTP failures as JSON.
func aeonErrorResponse(err error) (*http.Response, error) {
	status := http.StatusBadGateway
	code := ErrorCodeUpstreamError
	msg := "ASB upstream request failed" // transport errors may contain a private endpoint or query credentials

	var rpcErr *AeonRPCError
	if ok := asAeonRPCError(err, &rpcErr); ok {
		if rpcErr.HTTPStatus > 0 {
			status = safeAeonHTTPStatus(rpcErr.HTTPStatus)
		}
		if i := strings.LastIndex(rpcErr.Method, "/"); i >= 0 {
			method := rpcErr.Method[i+1:]
			code = "asb_" + strings.ToLower(method)
			if rpcErr.Method == aeonMethodAttach && status == http.StatusServiceUnavailable && rpcErr.Code == aeonOverloadCode {
				code = "asb_server_overloaded"
			}
			detail := rpcErr.Message
			if len(rpcErr.Body) > 0 {
				// A remote error may quote the uploaded file or tool result.
				detail = "upstream rejected the request"
			}
			msg = "ASB " + method + ": " + truncateAeon(detail, 240)
		}
	}

	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{"message": msg, "type": ErrorTypeUpstreamError, "code": code},
	})
	header := http.Header{"Content-Type": {"application/json"}}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(string(body))),
	}, nil
}

func asAeonRPCError(err error, target **AeonRPCError) bool {
	if err == nil {
		return false
	}
	if rpcErr, ok := err.(*AeonRPCError); ok {
		*target = rpcErr
		return true
	}
	return false
}

// safeAeonHTTPStatus 只放行合法的下游状态码；其余统一 502。
func safeAeonHTTPStatus(status int) int {
	if status < 400 || status > 599 {
		return http.StatusBadGateway
	}
	return status
}

// randomAeonID 生成本地 response id 后缀。
func randomAeonID() string {
	return rand.Text()
}

// ExecuteAeonResponsesRequest 是 Aeon 通道的 relay 执行器。
// 与 ExecuteOpenAIResponsesRequest 同形，可直接插进 ExecuteRelayStyleRequest。
func ExecuteAeonResponsesRequest(ctx context.Context, account *auth.Account, requestBody []byte, proxyOverride string, headers http.Header) (*http.Response, error) {
	tier := aeonRequestTier(requestBody, headers, account.IsForceFast())
	return executeAeonResponsesRequestForTier(ctx, account, requestBody, proxyOverride, tier, nil)
}

func executeAeonResponsesRequest(ctx context.Context, account *auth.Account, requestBody []byte, proxyOverride string, onText func()) (*http.Response, error) {
	tier := aeonRequestTier(requestBody, nil, account.IsForceFast())
	return executeAeonResponsesRequestForTier(ctx, account, requestBody, proxyOverride, tier, onText)
}

// Internal executor metadata, not upstream response headers. Keep the requested
// tier separate so a missing ASB confirmation is not reported as an actual tier.
const aeonRequestedTierHeader = "X-Aeon-Requested-Service-Tier"
const aeonActualTierHeader = "X-Aeon-Actual-Service-Tier"

func executeAeonResponsesRequestForTier(ctx context.Context, account *auth.Account, requestBody []byte, proxyOverride, requestedTier string, onText func()) (resp *http.Response, err error) {
	if denied := asbAdmissionError(ctx, asbRuntimeDB.Load()); denied != nil {
		return aeonErrorResponse(denied)
	}
	defer func() {
		if resp != nil && requestedTier != "" {
			resp.Header.Set(aeonRequestedTierHeader, requestedTier)
		}
	}()
	cfg := account.AeonConfig()
	if cfg.AccessToken == "" {
		return nil, ErrNoAvailableAccount()
	}
	if strings.TrimSpace(proxyOverride) != "" {
		cfg.ProxyURL = proxyOverride
	}

	plan, err := aeonPlanTools(requestBody)
	if err != nil {
		return aeonBadRequest(err)
	}
	owner, _ := ctx.Value(aeonOwnerKey{}).(int64)
	root := gjson.ParseBytes(requestBody)
	if err := aeonValidateResponsesReasoning(root); err != nil {
		return aeonBadRequest(err)
	}
	effort := aeonNormalizeEffort(root.Get("reasoning.effort").Str)
	if effort == "" {
		effort = "medium"
	}
	stream := root.Get("stream").Bool()
	model := aeonResolveModel(account, root.Get("model").String())
	credential := aeonStandbyKey(cfg, "", nil)
	claimID := account.DBID
	if claimID <= 0 {
		claimID = -1
	} // never use read-only lookup semantics in the executor
	var deliveryKey aeonDeliveryKey
	if owner != 0 && claimID > 0 && (root.Get("previous_response_id").Type == gjson.String || root.Get("input").IsArray()) {
		deliveryKey = aeonDeliveryKey{owner, claimID, credential, requestedTier, sha256.Sum256(requestBody)}
		if replay := deliveryKey.take(); replay != nil {
			return replay, nil
		}
	}
	resume, err := aeonLookupContinuationForTier(owner, requestBody, claimID, credential, requestedTier)
	if err != nil {
		if _, ok := err.(*AeonRPCError); ok {
			return aeonErrorResponse(err)
		}
		return aeonBadRequest(err)
	}
	var slot *aeonParkSlot
	var values, dynamicTools []any
	var kinds map[string]aeonToolKind
	if resume != nil {
		slot = resume.slot
		model = resume.park.model
		kinds = resume.park.kinds
		values = resume.values
		if !resume.chat && resume.park.effort != "" {
			effort = resume.park.effort
		}
		if !resume.chat || requestedTier == "" {
			requestedTier = resume.park.requestedServiceTier
		}
	} else {
		inputBody, err := plan.inputBody(requestBody)
		if err != nil {
			return aeonBadRequest(err)
		}
		inputBody, err = aeonCompletedHistory(inputBody)
		if err != nil {
			return aeonBadRequest(err)
		}
		values, err = aeonInputValues(inputBody)
		if err != nil {
			return aeonBadRequest(err)
		}
		kinds = plan.kinds
		if len(kinds) > 0 && (owner == 0 || account.DBID <= 0) {
			return aeonBadRequest(fmt.Errorf("ASB client tools require a key owner and stable account"))
		}
		dynamicTools = plan.values
	}
	responseID := "resp_aeon_" + randomAeonID()
	canStoreChat := owner != 0 && account.DBID > 0 && root.Get("store").Type != gjson.False
	if canStoreChat {
		responseID = aeonChatPrefix + randomAeonID()
		if resume == nil && len(kinds) == 0 {
			slot, err = aeonReserveNewChat(owner, responseID)
			if err != nil {
				return aeonErrorResponse(err)
			}
		}
	}
	if root.Get("parallel_tool_calls").Type == gjson.False {
		ctx = context.WithValue(ctx, aeonSerialCallsKey{}, true)
	}
	ctx = withAeonEffort(ctx, effort)
	run := func(ctx context.Context, live *aeonLiveStream) (*http.Response, error) {
		defer slot.release()
		var deliveryCopy *aeonDeliveryCopy
		if deliveryKey.owner != 0 && resume != nil {
			deliveryCopy = &aeonDeliveryCopy{key: deliveryKey, expires: resume.park.expires}
			if live != nil {
				live.copy = deliveryCopy
				live.copyTier = requestedTier
				live.clientWriter = live.w
				live.prefix = &aeonDeliveryBuffer{}
				live.w = io.MultiWriter(live.w, live.prefix)
			}
		}
		client, err := aeonHTTPClient(cfg)
		if err != nil {
			return aeonErrorResponse(err)
		}
		defer client.CloseIdleConnections()
		result, err := executeAeonTurn(ctx, client, cfg, model, requestedTier, values, dynamicTools, kinds, resume, onText)
		if err != nil {
			if checkpointErr := resume.allowReadRetry(); checkpointErr != nil {
				return aeonErrorResponse(checkpointErr)
			}
			return aeonErrorResponse(err)
		}
		result.evidence.Turn = diagnosticFingerprint(result.ThreadID + "\x00" + result.TurnID)
		result.evidence.Tool = len(result.ToolCalls) > 0
		// Validate all remaining wire frames before publishing a claimable ID.
		var deliver func() error
		if live != nil {
			deliver, err = live.prepareTerminal(result)
			if err != nil {
				return aeonErrorResponse(err)
			}
		}
		storeChat := len(result.ToolCalls) == 0 && canStoreChat
		if len(result.ToolCalls) > 0 || storeChat {
			p := &aeonParked{ephemeral: resume == nil || resume.park.ephemeral, owner: owner, account: account.DBID, credential: credential, thread: strings.Clone(result.ThreadID), turn: strings.Clone(result.TurnID), model: strings.Clone(model), kinds: kinds, completedTurns: result.previousTurns,
				effort: effort, requestedServiceTier: requestedTier, actualServiceTier: result.ActualServiceTier}
			if storeChat {
				if err := slot.saveChat(responseID, p); err != nil {
					rpc, full := err.(*AeonRPCError)
					if !full || rpc.Method != "/ChatCapacity" {
						return aeonErrorResponse(err)
					}
					// A previously admitted tool turn has already done the work.
					// Never discard its answer or suggest retrying a consumed call.
					result.chatStoreFull = true
					if live != nil {
						var encodeErr error
						deliver, encodeErr = live.prepareTerminal(result)
						if encodeErr != nil {
							return aeonErrorResponse(encodeErr)
						}
					}
				}
			} else {
				p.seenText, p.seenRequests = result.seenText, result.seenRequests
				p.late, p.usageSeen = result.late, result.usageSeen
				if resume != nil && !resume.chat {
					p.instructions = resume.park.instructions
					p.history = resume.history
					p.policyHistory = resume.policyHistory
				} else {
					p.instructions = aeonDigestJSON(root.Get("instructions").Raw, false)
					input := root.Get("input")
					if input.IsArray() {
						input.ForEach(func(_, it gjson.Result) bool {
							digest := aeonDigestJSON(it.Raw, true)
							p.history.add(digest)
							if aeonPolicyMessage(it) {
								p.policyHistory.add(aeonPolicyDigest(it))
							}
							return true
						})
					} else if input.Exists() {
						p.history.add(aeonDigestJSON(input.Raw, true))
					}
				}
				for _, it := range aeonOutputItems(result, responseID, requestBody) {
					raw, _ := json.Marshal(it)
					digest := aeonDigestJSON(string(raw), true)
					p.history.add(digest)
					p.lastOutput.add(digest)
				}
				for _, c := range result.ToolCalls {
					p.calls = append(p.calls, aeonPendingCall{id: c.CallID, request: c.RequestID, custom: c.Custom})
				}
				if err := slot.park(responseID, p); err != nil {
					return aeonErrorResponse(err)
				}
				result.late = p.late
			}
		}

		if live != nil {
			return nil, deliver()
		}
		body := aeonResponsesJSON(result, responseID, requestBody)
		header := make(http.Header, 3)
		header.Set("Content-Type", "application/json")
		header.Set("X-Aeon-Thread-Id", result.ThreadID)
		header.Set("X-Aeon-Usage-State", result.usageState())
		if result.ActualServiceTier != "" {
			header.Set(aeonActualTierHeader, result.ActualServiceTier)
		}
		if result.TurnID != "" {
			header.Set("X-Aeon-Turn-Id", result.TurnID)
		}

		var reader io.ReadCloser = io.NopCloser(bytes.NewReader(body))
		if deliveryCopy != nil {
			deliveryCopy.wire = body
			deliveryCopy.header = header.Clone()
			deliveryCopy.header.Set(aeonRequestedTierHeader, requestedTier)
			reader = &aeonDeliveryReader{ReadCloser: reader, failure: sync.OnceFunc(deliveryCopy.save)}
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			Status:        "200 OK",
			Header:        header,
			Body:          &aeonReceiptBody{reader, result.late, result.evidence},
			ContentLength: int64(len(body)),
		}, nil
	}
	if stream {
		return aeonRunStream(ctx, responseID, requestedTier, run)
	}
	return run(ctx, nil)
}
