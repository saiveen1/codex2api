package proxy

// Aeon 通道的 relay 入口：把 OpenAI Responses 请求体翻成 ASB 提示词，
// 跑一次单轮，再把结果包成标准 Responses SSE 响应体。
//
// 这个文件只做「形状转换」。协议本身在 aeon_upstream.go。
// 之所以包成 *http.Response 返回，是为了与 ExecuteOpenAIResponsesRequest
// 完全同形——后面的解析、记账、重试、冷却全部原样复用，不需要碰下游管道。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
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

// aeonToolOutputItems 把工具调用转成 Responses 的 function_call 项。
// 下游从 response.completed 的 output 里取工具调用，文本项可以为空。
func aeonToolOutputItems(result *AeonResponsesResult, requestBody []byte) []any {
	if result == nil || len(result.ToolCalls) == 0 {
		return nil
	}
	items := make([]any, 0, len(result.ToolCalls))
	for _, call := range result.ToolCalls {
		items = append(items, map[string]any{
			"type":      "function_call",
			"id":        "fc_" + call.CallID,
			"call_id":   call.CallID,
			"name":      aeonRestoreToolName(call.Name, requestBody),
			"arguments": call.Arguments,
			"status":    "completed",
		})
	}
	return items
}

// aeonOutputItems 组装最终的 output：有工具时只保留工具项。
func aeonOutputItems(result *AeonResponsesResult, responseID string, requestBody []byte) []any {
	if items := aeonToolOutputItems(result, requestBody); len(items) > 0 {
		return items
	}
	return []any{map[string]any{
		"type":   "message",
		"id":     "msg_" + responseID,
		"role":   "assistant",
		"status": "completed",
		"content": []any{
			map[string]any{"type": "output_text", "text": result.Text, "annotations": []any{}},
		},
	}}
}

// aeonResponsesJSON 构造非流式的 Responses 响应体。
func aeonResponsesJSON(result *AeonResponsesResult, responseID string, requestBody []byte) []byte {
	created := time.Now().Unix()
	usage := result.Usage
	if usage == nil {
		usage = map[string]any{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}
	}
	payload := map[string]any{
		"id":         responseID,
		"object":     "response",
		"created_at": created,
		"model":      result.Model,
		"status":     "completed",
		"output":     aeonOutputItems(result, responseID, requestBody),
		"usage":      usage,
	}
	out, _ := json.Marshal(payload)
	return out
}

// aeonResponsesSSE 构造流式 Responses SSE 体。
//
// 只发下游真正会消费的几帧：created → output_item.added →
// output_text.delta（整段一次） → output_text.done →
// output_item.done → completed。
func aeonResponsesSSE(result *AeonResponsesResult, responseID string, requestBody []byte) []byte {
	created := time.Now().Unix()
	usage := result.Usage
	if usage == nil {
		usage = map[string]any{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}
	}
	msgID := "msg_" + responseID

	var sb strings.Builder
	emit := func(event string, payload any) {
		raw, err := json.Marshal(payload)
		if err != nil {
			return
		}
		if event != "" {
			sb.WriteString("event: ")
			sb.WriteString(event)
			sb.WriteString("\n")
		}
		sb.WriteString("data: ")
		sb.Write(raw)
		sb.WriteString("\n\n")
	}

	base := map[string]any{"id": responseID, "object": "response", "created_at": created, "model": result.Model}

	emit("response.created", map[string]any{
		"type": "response.created", "response": mergeAeonMap(base, map[string]any{"status": "in_progress", "output": []any{}}),
	})
	toolItems := aeonToolOutputItems(result, requestBody)
	if len(toolItems) > 0 {
		// 工具轮：逐条发 function_call 的 added/done，客户端据此去跑工具。
		for index, item := range toolItems {
			obj, _ := item.(map[string]any)
			callID, _ := obj["call_id"].(string)
			emit("response.output_item.added", map[string]any{
				"type": "response.output_item.added", "output_index": index, "item_id": "fc_" + callID,
				"item": map[string]any{"type": "function_call", "id": "fc_" + callID, "call_id": callID,
					"name": obj["name"], "arguments": "", "status": "in_progress"},
			})
			if args, _ := obj["arguments"].(string); args != "" {
				emit("response.function_call_arguments.delta", map[string]any{
					"type": "response.function_call_arguments.delta", "item_id": "fc_" + callID,
					"output_index": index, "delta": args,
				})
				emit("response.function_call_arguments.done", map[string]any{
					"type": "response.function_call_arguments.done", "item_id": "fc_" + callID,
					"output_index": index, "arguments": args,
				})
			}
			emit("response.output_item.done", map[string]any{
				"type": "response.output_item.done", "output_index": index, "item_id": "fc_" + callID,
				"item": obj,
			})
		}
	} else {
		emit("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": 0, "item_id": msgID,
			"item": map[string]any{"type": "message", "id": msgID, "role": "assistant", "status": "in_progress", "content": []any{}},
		})
		if result.Text != "" {
			emit("response.output_text.delta", map[string]any{
				"type": "response.output_text.delta", "item_id": msgID, "output_index": 0, "content_index": 0,
				"delta": result.Text,
			})
		}
		emit("response.output_text.done", map[string]any{
			"type": "response.output_text.done", "item_id": msgID, "output_index": 0, "content_index": 0,
			"text": result.Text,
		})
		emit("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": 0, "item_id": msgID,
			"item": map[string]any{
				"type": "message", "id": msgID, "role": "assistant", "status": "completed",
				"content": []any{map[string]any{"type": "output_text", "text": result.Text, "annotations": []any{}}},
			},
		})
	}
	emit("response.completed", map[string]any{
		"type": "response.completed",
		"response": mergeAeonMap(base, map[string]any{
			"status": "completed",
			"output": aeonOutputItems(result, responseID, requestBody),
			"usage":  usage,
		}),
	})
	sb.WriteString("data: [DONE]\n\n")
	return []byte(sb.String())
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

// aeonStreamingBody 把静态 SSE 字节包成 http.Response 的 Body。
// 下游按行读 SSE，一次性写完即可，不需要真流式。
func aeonStreamingBody(payload []byte) io.ReadCloser {
	return io.NopCloser(strings.NewReader(string(payload)))
}

// aeonErrorResponse 把上游错误翻成标准 Responses 错误流/JSON。
func aeonErrorResponse(err error, stream bool, responseID string) (*http.Response, error) {
	status := http.StatusBadGateway
	code := ErrorCodeUpstreamError
	msg := err.Error()

	var rpcErr *AeonRPCError
	if ok := asAeonRPCError(err, &rpcErr); ok {
		if rpcErr.HTTPStatus > 0 {
			status = safeAeonHTTPStatus(rpcErr.HTTPStatus)
		}
		if rpcErr.Code != "" {
			code = rpcErr.Code
		}
		if rpcErr.Message != "" {
			msg = rpcErr.Message
		}
	}

	var body []byte
	if stream {
		payload, _ := json.Marshal(map[string]any{
			"type": "response.failed",
			"response": map[string]any{
				"id":     responseID,
				"object": "response",
				"status": "failed",
				"error":  map[string]any{"code": code, "message": msg},
			},
		})
		body = []byte("data: " + string(payload) + "\n\n")
	} else {
		body, _ = json.Marshal(map[string]any{
			"error": map[string]any{"message": msg, "type": code, "code": code},
		})
	}

	header := make(http.Header, 2)
	if stream {
		header.Set("Content-Type", "text/event-stream")
	} else {
		header.Set("Content-Type", "application/json")
	}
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
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// ExecuteAeonResponsesRequest 是 Aeon 通道的 relay 执行器。
// 与 ExecuteOpenAIResponsesRequest 同形，可直接插进 ExecuteRelayStyleRequest。
func ExecuteAeonResponsesRequest(ctx context.Context, account *auth.Account, requestBody []byte, proxyOverride string, headers http.Header) (*http.Response, error) {
	cfg := account.AeonConfig()
	if cfg.AccessToken == "" {
		return nil, ErrNoAvailableAccount()
	}
	if strings.TrimSpace(proxyOverride) != "" {
		cfg.ProxyURL = proxyOverride
	}

	model, prompt, stream := aeonPromptFromResponses(requestBody)
	if prompt == "" {
		return aeonErrorResponse(fmt.Errorf("aeon: request contains no text input"), stream, "resp_aeon_empty")
	}
	if model == "" {
		model = cfg.DefaultModel
	}

	responseID := "resp_aeon_" + randomAeonID()
	client, err := aeonHTTPClient(cfg)
	if err != nil {
		return aeonErrorResponse(err, stream, responseID)
	}

	dynamicTools := aeonDynamicTools(requestBody)
	result, err := executeAeonSingleTurn(ctx, client, cfg, model, prompt, dynamicTools)
	if err != nil {
		return aeonErrorResponse(err, stream, responseID)
	}

	var body []byte
	contentType := "application/json"
	if stream {
		body = aeonResponsesSSE(result, responseID, requestBody)
		contentType = "text/event-stream"
	} else {
		body = aeonResponsesJSON(result, responseID, requestBody)
	}

	header := make(http.Header, 3)
	header.Set("Content-Type", contentType)
	header.Set("X-Aeon-Thread-Id", result.ThreadID)
	if result.TurnID != "" {
		header.Set("X-Aeon-Turn-Id", result.TurnID)
	}

	return &http.Response{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Header:        header,
		Body:          aeonStreamingBody(body),
		ContentLength: int64(len(body)),
	}, nil
}
