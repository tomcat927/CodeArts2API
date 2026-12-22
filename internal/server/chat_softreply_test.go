package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"codearts2api/internal/codearts"
	"codearts2api/internal/registry"
	"codearts2api/internal/store"
)

// moderationBody 是上游纯文本审核拒绝的模板话术（实测 HTTP 403，不带业务码）。
// 特征串「我无法提供关于您提问内容的建议」必须被 moderationMarkers 命中。
const moderationBody = "抱歉，我无法提供关于您提问内容的建议。作为 AI 编程助手，我更擅长协助您处理代码编写、代码调试、架构设计或技术实现。"

// newSoftReplyServer 构造一个上游永远回「403 审核拒绝」的 Server（不碰网络）。
//
// 账号用永久 AK/SK（newAdminTestServer 的约定），凭据解析不发起续期请求；
// transport 替换后推理端点的 403 由内存应答给出。
func newSoftReplyServer(t *testing.T) *Server {
	t.Helper()
	s := newAdminTestServer(t, "a")
	s.Reg.Replace(registry.FromBuiltin([]codearts.BuiltinModel{
		{ModelID: "glm-5.3", Enable: true},
	}))
	s.Up.HTTP.Transport = probeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return probeFakeResponse(r, http.StatusForbidden, moderationBody), nil
	})
	return s
}

// softReplyRequest 构造一个本机直连的 /v1/* 请求（未签发密钥时只有本机放行）。
func softReplyRequest(target, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:5555"
	r.Header.Set("Content-Type", "application/json")
	return r
}

const chatBody = `{"model":"glm-5.3","stream":%s,"messages":[{"role":"user","content":"hi"}]}`
const anthropicBody = `{"model":"glm-5.3","max_tokens":64,"stream":%s,"messages":[{"role":"user","content":"hi"}]}`

// TestModerationSoftReplyOpenAIBlocking 非流式：审核拒绝 → 200 + 网关提示文本。
//
// 回归背景：软失败之前，这条路径回 `400 invalid_request_error`，Agent 客户端
// （Claude Code / OpenCode 等）把 4xx 当不可恢复错误，一次审核拒绝就终止整个任务。
func TestModerationSoftReplyOpenAIBlocking(t *testing.T) {
	s := newSoftReplyServer(t)
	rec := httptest.NewRecorder()
	s.withAuth(s.handleChatCompletions)(rec, softReplyRequest("/v1/chat/completions", fmt.Sprintf(chatBody, "false")))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是合法 chat.completion: %v", err)
	}
	if len(resp.Choices) != 1 {
		t.Fatalf("choices 数量 = %d，期望 1", len(resp.Choices))
	}
	if resp.Choices[0].Message.Content != moderationNotice {
		t.Errorf("content 应为网关提示文本，得到 %.60q", resp.Choices[0].Message.Content)
	}
	if resp.Choices[0].Message.Role != "assistant" {
		t.Errorf("role = %q，期望 assistant", resp.Choices[0].Message.Role)
	}
	if resp.Choices[0].FinishReason != "stop" {
		t.Errorf("finish_reason = %q，期望 stop", resp.Choices[0].FinishReason)
	}

	// 日志仍记「审核」失败：客户端拿到 200，但统计口径不能把它当成成功。
	entry := s.Store.Logs(1)[0]
	if entry.ErrClass != "moderation" {
		t.Errorf("err_class = %q，期望 moderation", entry.ErrClass)
	}
	if entry.Status != http.StatusOK {
		t.Errorf("日志 status = %d，期望 200（客户端实际收到的状态码）", entry.Status)
	}
	if !strings.Contains(entry.Err, "403") {
		t.Errorf("日志 err 应保留上游 403 原文，得到 %q", entry.Err)
	}
}

// TestModerationSoftReplyOpenAIStreaming 流式：审核拒绝发生在首个分片之前，
// 软失败输出一条合法 SSE（content 增量 → finish_reason=stop → [DONE]）。
func TestModerationSoftReplyOpenAIStreaming(t *testing.T) {
	s := newSoftReplyServer(t)
	rec := httptest.NewRecorder()
	s.withAuth(s.handleChatCompletions)(rec, softReplyRequest("/v1/chat/completions", fmt.Sprintf(chatBody, "true")))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q，期望 text/event-stream", ct)
	}
	raw := rec.Body.String()
	if !strings.HasSuffix(strings.TrimSpace(raw), "data: [DONE]") {
		t.Errorf("流应以 [DONE] 收尾: %q", raw)
	}
	if !strings.Contains(raw, moderationNotice) {
		t.Error("流里应包含网关提示文本")
	}
	// 最后一个带 choices 的分片必须以 finish_reason=stop 收尾。
	var lastFinish string
	for _, line := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(line, "data: ") || strings.Contains(line, "[DONE]") {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta        map[string]any `json:"delta"`
				FinishReason *string        `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk); err != nil {
			t.Fatalf("分片不是合法 JSON: %v (%s)", err, line)
		}
		if len(chunk.Choices) > 0 && chunk.Choices[0].FinishReason != nil {
			lastFinish = *chunk.Choices[0].FinishReason
		}
	}
	if lastFinish != "stop" {
		t.Errorf("最后分片的 finish_reason = %q，期望 stop", lastFinish)
	}
}

// TestModerationSoftReplyAnthropicBlocking Anthropic 非流式：200 message，
// 提示文本位于首个 text 内容块，stop_reason=end_turn。
func TestModerationSoftReplyAnthropicBlocking(t *testing.T) {
	s := newSoftReplyServer(t)
	rec := httptest.NewRecorder()
	s.withAuth(s.handleAnthropicMessages)(rec, softReplyRequest("/v1/messages", fmt.Sprintf(anthropicBody, "false")))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body: %s", rec.Code, rec.Body.String())
	}
	var msg struct {
		Type       string `json:"type"`
		Role       string `json:"role"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil {
		t.Fatalf("响应不是合法 Anthropic message: %v", err)
	}
	if msg.Type != "message" || msg.Role != "assistant" {
		t.Errorf("type/role = %q/%q，期望 message/assistant", msg.Type, msg.Role)
	}
	if msg.StopReason != "end_turn" {
		t.Errorf("stop_reason = %q，期望 end_turn", msg.StopReason)
	}
	if len(msg.Content) == 0 || msg.Content[0].Type != "text" || msg.Content[0].Text != moderationNotice {
		t.Errorf("首个内容块应为网关提示文本，得到 %+v", msg.Content)
	}
}

// TestModerationSoftReplyAnthropicStreaming Anthropic 流式：完整事件序列
// message_start → text 块 → message_stop，客户端无需特判。
func TestModerationSoftReplyAnthropicStreaming(t *testing.T) {
	s := newSoftReplyServer(t)
	rec := httptest.NewRecorder()
	s.withAuth(s.handleAnthropicMessages)(rec, softReplyRequest("/v1/messages", fmt.Sprintf(anthropicBody, "true")))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body: %s", rec.Code, rec.Body.String())
	}
	events := map[string]bool{}
	noticeInDelta := false
	for _, seg := range strings.Split(rec.Body.String(), "event: ") {
		if seg == "" {
			continue
		}
		name := seg[:strings.IndexByte(seg, '\n')]
		events[name] = true
		if name == "content_block_delta" && strings.Contains(seg, moderationNotice) {
			noticeInDelta = true
		}
		if name == "message_delta" && !strings.Contains(seg, `"stop_reason":"end_turn"`) {
			t.Errorf("message_delta 的 stop_reason 应为 end_turn: %s", seg)
		}
	}
	for _, want := range []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"} {
		if !events[want] {
			t.Errorf("缺少事件 %s，实际事件: %v", want, events)
		}
	}
	if !noticeInDelta {
		t.Error("text_delta 里应包含网关提示文本")
	}
}

// TestModerationSoftReplyDisabled 关闭开关后维持旧语义：400 invalid_request_error。
func TestModerationSoftReplyDisabled(t *testing.T) {
	s := newSoftReplyServer(t)
	s.Store.UpdateSettings(func(st *store.Settings) { st.ModerationSoftReply = false })

	rec := httptest.NewRecorder()
	s.withAuth(s.handleChatCompletions)(rec, softReplyRequest("/v1/chat/completions", fmt.Sprintf(chatBody, "false")))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "invalid_request_error") {
		t.Errorf("错误类型应为 invalid_request_error: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "上游 HTTP 403") {
		t.Errorf("错误信息应保留上游原文: %s", rec.Body.String())
	}
}

// TestModerationSoftReplyOnlyForModeration 软失败只对审核拒绝生效：
// 其他错误（上游 5xx）必须维持原语义，否则客户端失去「哪里坏了」的信号。
func TestModerationSoftReplyOnlyForModeration(t *testing.T) {
	s := newSoftReplyServer(t)
	s.Up.HTTP.Transport = probeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return probeFakeResponse(r, http.StatusInternalServerError, "boom"), nil
	})

	rec := httptest.NewRecorder()
	s.withAuth(s.handleChatCompletions)(rec, softReplyRequest("/v1/chat/completions", fmt.Sprintf(chatBody, "false")))

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("状态码 = %d，期望 502（软失败不得吞掉非审核错误）", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "upstream_error") {
		t.Errorf("错误类型应为 upstream_error: %s", rec.Body.String())
	}
}
