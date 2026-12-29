package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"codearts2api/internal/apierr"
	"codearts2api/internal/codearts"
	"codearts2api/internal/protocol"
	"codearts2api/internal/registry"
	"codearts2api/internal/store"
)

// chatRequest 是 OpenAI Chat Completions 的请求体（仅取网关需要处理的字段）。
//
// 其余字段（tools / response_format / temperature / …）不解析，
// 而是原样转发给上游 —— 上游本身就是 OpenAI 兼容协议，无需转换。
type chatRequest struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

// moderationNotice 是「审核软失败」时注入给客户端的提示文本。
//
// 它不是模型输出：请求根本没送达上游。文案必须满足四点 ——
// 让人一眼看出这不是模型回答；说清网关已自动换号重试仍被拒；
// 说清「原样重试同样被拒，别浪费尝试」；给出可操作的下一步
// （改写可疑内容 / 拆小任务）。
const moderationNotice = "【网关提示，不是模型回答】本次请求被上游内容审核拒绝（HTTP 403），没有送达模型。网关已自动换号重试仍被拒——该拦截由请求内容决定，原样重试同样会被拒。常见诱因：对话里恰好包含敏感内容（整页网页原文、日志、报错样本、图片等）。请改写或删减最近一条消息里的可疑内容后再试；定位不了就拆小任务或另开会话。"

// moderationNoticeLen 是提示文本的字符数（写请求日志的 outLen 用）。
var moderationNoticeLen = len([]rune(moderationNotice))

// moderationSoftReply 报告这次失败是否走「审核软失败」：开关打开，且错误确实是
// 上游内容审核拒绝。其他错误（凭据失效、参数越界、网络抖动…）一律维持原语义，
// 否则客户端会失去「哪里坏了」的信号。
func (s *Server) moderationSoftReply(err error) bool {
	return s.Store.Settings().ModerationSoftReply && codearts.IsContentModerationError(err)
}

// moderationCompletion 构造软失败时返回给 OpenAI 客户端的 chat.completion。
// 形状与正常补全一致（finish_reason=stop），客户端无需特判。
func moderationCompletion(model string) []byte {
	raw, _ := json.Marshal(map[string]any{
		"id":      "chatcmpl-" + codearts.RandomHex(12),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": moderationNotice},
			"finish_reason": "stop",
		}},
	})
	return raw
}

// moderationDeltaChunk 构造一条带提示文本的 OpenAI 流式分片，
// 供 Anthropic 流式路径复用（anthropicStream.consume 只吃 OpenAI 分片）。
func moderationDeltaChunk() []byte {
	raw, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"index": 0,
			"delta": map[string]any{"role": "assistant", "content": moderationNotice},
		}},
	})
	return raw
}

// streamModerationNotice 以 OpenAI SSE 输出软失败提示：
// 事件序列与正常流一致（content 增量 → finish_reason=stop → [DONE]）。
func streamModerationNotice(w http.ResponseWriter, flusher http.Flusher, model string) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	id := "chatcmpl-" + codearts.RandomHex(12)
	created := time.Now().Unix()
	chunk := func(delta map[string]any, finish any) {
		raw, _ := json.Marshal(map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
	}
	chunk(map[string]any{"role": "assistant", "content": moderationNotice}, nil)
	chunk(map[string]any{}, "stop")
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	flusher.Flush()
}

// handleChatCompletions 是 /v1/chat/completions 的主入口。
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	start := time.Now()

	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "读取请求体失败: "+err.Error(), "invalid_request_error")
		return
	}

	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体解析失败: "+err.Error(), "invalid_request_error")
		return
	}
	if len(req.Messages) == 0 {
		writeErr(w, http.StatusBadRequest, "messages 不能为空", "invalid_request_error")
		return
	}

	settings := s.Store.Settings()
	model, err := s.resolveModel(settings, req.Model)
	if err != nil {
		writeErr(w, apierr.From(err).Status, err.Error(), "invalid_request_error")
		return
	}
	if !settings.AllowCreditModels {
		writeErr(w, http.StatusForbidden,
			"模型 "+model.ID+" 会真实消耗积分，当前已在控制台关闭。如需使用请开启「允许计费模型」。",
			"invalid_request_error")
		return
	}

	upBody, err := rewriteModel(body, model.ID, req.Stream)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体改写失败: "+err.Error(), "invalid_request_error")
		return
	}

	key := extractKey(r)
	timeout := time.Duration(settings.RequestTimeout) * time.Second
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	promptLen := protocol.EstimatePromptLen(body)

	if req.Stream {
		s.streamChat(w, r, upBody, model, key, timeout, start, promptLen)
		return
	}
	s.blockingChat(w, r, upBody, model, key, timeout, start, promptLen)
}

// blockingChat 收集完整回复后一次性返回。
func (s *Server) blockingChat(w http.ResponseWriter, r *http.Request, body []byte, model registry.Model, key string, timeout time.Duration, start time.Time, promptLen int) {
	var (
		raw    []byte
		outLen int
	)

	acct, tried, err := s.withAccountRetry(r.Context(), timeout, func(ctx context.Context, acct *codearts.Account) error {
		res, err := s.chatOnce(ctx, acct, model, body)
		if err != nil {
			return err
		}
		raw = res
		return nil
	})
	if err != nil {
		// 审核软失败：返回 200 + 网关提示文本，让 Agent 客户端把提示当普通回复读，
		// 对话不至于被一次 400 终止。日志仍按「审核」分类记失败，统计口径不变。
		if s.moderationSoftReply(err) {
			s.record(key, acct, model.ID, false, http.StatusOK, start, promptLen, moderationNoticeLen, tried, err)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(moderationCompletion(model.ID))
			return
		}
		e := apierr.From(err)
		s.record(key, acct, model.ID, false, e.Status, start, promptLen, 0, tried, err)
		writeErr(w, e.Status, err.Error(), e.OpenAI)
		return
	}

	outLen = completionLen(raw)
	s.record(key, acct, model.ID, false, http.StatusOK, start, promptLen, outLen, tried, nil)

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// streamChat 以 OpenAI SSE 格式流式返回（上游本身就是 SSE，做透明转发 + 错误识别）。
func (s *Server) streamChat(w http.ResponseWriter, r *http.Request, body []byte, model registry.Model, key string, timeout time.Duration, start time.Time, promptLen int) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "服务端不支持流式响应", "server_error")
		return
	}

	// 先尝试建立上游连接；失败时还能以普通 HTTP 错误返回。
	var (
		started   bool
		outLen    int
		streamErr error
	)

	acct, tried, err := s.withAccountRetry(r.Context(), timeout, func(ctx context.Context, acct *codearts.Account) error {
		return s.streamOnce(ctx, acct, model, body, func(chunk []byte) error {
			if !started {
				h := w.Header()
				h.Set("Content-Type", "text/event-stream; charset=utf-8")
				h.Set("Cache-Control", "no-cache")
				h.Set("Connection", "keep-alive")
				h.Set("X-Accel-Buffering", "no")
				h.Set("X-Content-Type-Options", "nosniff")
				w.WriteHeader(http.StatusOK)
				started = true
			}
			outLen += deltaLen(chunk)
			if _, err := fmt.Fprintf(w, "data: %s\n\n", chunk); err != nil {
				return err
			}
			flusher.Flush()
			return nil
		})
	})
	streamErr = err

	if !started {
		// 上游连一次都没成功：按普通错误返回，客户端能拿到明确的状态码
		e := apierr.From(err)
		// 审核软失败：审核拒绝一定发生在首个分片之前（此刻必然 !started），
		// 仍可用一条合法的 SSE 流收尾 —— 客户端把提示当普通增量读。
		if s.moderationSoftReply(err) {
			streamModerationNotice(w, flusher, model.ID)
			s.record(key, acct, model.ID, true, http.StatusOK, start, promptLen, moderationNoticeLen, tried, err)
			return
		}
		msg := "全部账号均不可用"
		if err != nil {
			msg = err.Error()
		}
		s.record(key, acct, model.ID, true, e.Status, start, promptLen, outLen, tried, err)
		writeErr(w, e.Status, msg, e.OpenAI)
		return
	}

	if streamErr != nil {
		// 已经在流里了，只能以 SSE 错误块收尾（OpenAI 客户端只看 error 对象）
		e := apierr.From(streamErr)
		errChunk, _ := json.Marshal(map[string]any{
			"error": map[string]any{
				"message": streamErr.Error(),
				"type":    e.OpenAI,
				"code":    e.Status,
			},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", errChunk)
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	flusher.Flush()

	s.record(key, acct, model.ID, true, apierr.From(streamErr).Status, start, promptLen, outLen, tried, streamErr)
}

// chatOnce 用指定账号发一次非流式请求。
//
// 上游对个别模型（实测 glm-5.3）的非流式接口只回一个空 body 的 400，
// 这里检测到该特征后自动改用「流式 + 本地聚合」，对客户端保持非流式语义。
func (s *Server) chatOnce(ctx context.Context, acct *codearts.Account, model registry.Model, body []byte) ([]byte, error) {
	sess, err := s.Cred.Session(ctx, acct, s.resolveOptions())
	if err != nil {
		return nil, err
	}

	if model.StreamOnly {
		return s.aggregateViaStream(ctx, sess, model, body)
	}

	raw, err := s.Up.Chat(ctx, sess, model.ID, body)
	if err != nil {
		if codearts.IsEmptyRejection(err) {
			s.Reg.MarkStreamOnly(model.ID)
			if agg, aerr := s.aggregateViaStream(ctx, sess, model, body); aerr == nil {
				return agg, nil
			} else {
				return nil, aerr
			}
		}
		return nil, err
	}
	if msg, status, bad := codearts.IsUpstreamBusinessError(raw); bad {
		return nil, codearts.UpstreamBusinessError(status, msg)
	}
	return raw, nil
}

// aggregateViaStream 用流式请求取回分片，再在本地聚合成一次性响应。
func (s *Server) aggregateViaStream(ctx context.Context, sess *codearts.Session, model registry.Model, body []byte) ([]byte, error) {
	streamBody, err := rewriteStream(body, true)
	if err != nil {
		return nil, err
	}
	var chunks [][]byte
	err = s.Up.ChatStream(ctx, sess, model.ID, streamBody, func(chunk []byte) error {
		if msg, status, bad := codearts.IsUpstreamBusinessError(chunk); bad {
			return codearts.UpstreamBusinessError(status, msg)
		}
		chunks = append(chunks, append([]byte(nil), chunk...))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return codearts.AggregateSSE(chunks)
}

// streamOnce 用指定账号发一次流式请求，逐块回调。
func (s *Server) streamOnce(ctx context.Context, acct *codearts.Account, model registry.Model, body []byte, onChunk func([]byte) error) error {
	sess, err := s.Cred.Session(ctx, acct, s.resolveOptions())
	if err != nil {
		return err
	}
	return s.Up.ChatStream(ctx, sess, model.ID, body, func(chunk []byte) error {
		if msg, status, bad := codearts.IsUpstreamBusinessError(chunk); bad {
			return codearts.UpstreamBusinessError(status, msg)
		}
		return onChunk(chunk)
	})
}

// 重试相关常量。
//
// 尝试次数与账号数量**解耦**：上游最常见的失败是「每账号 3 个并发会话」打满
// （TM.00001041），此时账号本身是健康的，只要退避重试即可 —— 如果只有 1 个账号
// 就退化成「不重试」，客户端会直接拿到 502。
const (
	// defaultMaxAttempts 是设置里未配置时的尝试次数。
	defaultMaxAttempts = 3
	// maxAttemptsCap 是尝试次数上限，防止设置被填成很大时长时间占用连接。
	maxAttemptsCap = 8
	// transientBaseWait 是临时性故障的退避基数（第 n 次退避 = n * base）。
	// 上游会话释放需要时间，太短（曾经是 300ms）基本等于不退避。
	transientBaseWait = time.Second
	// transientMaxWait 是单次退避上限。
	transientMaxWait = 3 * time.Second
	// moderationRetryWait 是审核拒绝换号重试前的固定等待。
	// 审核不是并发/限流问题，退避只为避开上游对相同内容可能的短窗缓存。
	moderationRetryWait = time.Second
)

// transientBackoff 返回第 n 次临时性故障后的退避时长（n 从 1 开始）：
// base、2*base、…，封顶 max。抽成纯函数是为了让「退避序列」能被单测钉住 ——
// 之前这里只有一条 `n * base` 的内联表达式，退避写错（比如恒为 0）不会有任何
// 测试失败，只会在线上表现为「重试等于没退避」。
func transientBackoff(n int) time.Duration {
	if n <= 0 {
		return 0
	}
	return min(time.Duration(n)*transientBaseWait, transientMaxWait)
}

// waitRetry 是重试前的等待。测试会替换它以避免真的睡满 1~3 秒；
// 生产路径始终是「可被 ctx 打断的定时等待」。
var waitRetry = func(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// withAccountRetry 选账号并在失败时重试。
//
// 返回本次实际使用的账号（可能为 nil）、实际尝试的账号数（供日志记录）、错误。
// tried 让控制台能看出「一次成功」与「重试 N 次后失败」的区别 —— 请求侧错误恒为 1。
func (s *Server) withAccountRetry(ctx context.Context, timeout time.Duration, fn func(context.Context, *codearts.Account) error) (*codearts.Account, int, error) {
	accts := s.Store.Accounts()
	if len(accts) == 0 {
		return nil, 0, apierr.NoAccount
	}
	attempts := s.Store.Settings().MaxRetries
	if attempts <= 0 {
		attempts = defaultMaxAttempts
	}
	if attempts > maxAttemptsCap {
		attempts = maxAttemptsCap
	}

	var lastErr error
	var used *codearts.Account
	transientWaits := 0
	tried := 0
	// spent 是已消耗的重试预算（不含「积分耗尽换号」）；积分耗尽改成停用该号后
	// 继续换下一个，直到整个账号池都没有可用账号（NextAccount 返回 nil）。
	// 2026-12-29 线上：13 个号里 12 个耗尽，MaxRetries=3 用完还没轮到剩下的好号，
	// 客户端拿到 400。
	spent := 0
	exhaustedSwaps := 0
	for spent < attempts {
		acct := s.Store.NextAccount()
		if acct == nil {
			break
		}
		tried++
		used = acct
		// 在飞计数供 NextAccount 的「到期积分优先」跳过已打满并发上限的账号
		s.Store.AcquireAccount(acct.ID)
		cctx, cancel := context.WithTimeout(ctx, timeout)
		err := fn(cctx, acct)
		cancel()
		s.Store.ReleaseAccount(acct.ID)

		if err == nil {
			s.Store.MarkAccountResult(acct.ID, true, "")
			return acct, tried, nil
		}
		lastErr = err
		// 客户端主动断开（curl/浏览器提前关连接）不是账号故障，不应计入失败
		if ctx.Err() != nil {
			break
		}
		// 临时性故障（并发上限 / 429 / 5xx）：账号本身没问题，退避后重试
		if codearts.IsTransientUpstream(err) {
			spent++
			if spent >= attempts {
				break
			}
			transientWaits++
			if err := waitRetry(ctx, transientBackoff(transientWaits)); err != nil {
				return used, tried, lastErr
			}
			continue
		}
		// 网络层抖动（连接中断 `unexpected EOF` / 单次请求超时 `context deadline
		// exceeded`）：账号本身没坏，退避后换号重试。
		//
		// 2026-11-03 线上事故：这两类错误此前落到下面的 MarkAccountResult(false)，
		// 一次抖动就把账号标成 error，而 NextAccount 又只挑 Failures==0 的账号，
		// 等于永久踢出轮转。它们既不是上游业务错误，也不是请求非法，必须单独判。
		if codearts.IsTransientNetwork(err) {
			spent++
			if spent >= attempts {
				break
			}
			transientWaits++
			if err := waitRetry(ctx, transientBackoff(transientWaits)); err != nil {
				return used, tried, lastErr
			}
			continue
		}
		// 审核拒绝（moderation 是 client_request 的子集，必须先于它判定）：
		// 默认换号重试 —— 文本审核是否存在账号差异 / 非确定性未复测（旧结论
		// 「换号同样被拒」是 2026-11-01 图片审核的单点实测），重试成本极低，
		// attempts 会如实写进日志。仍被拒时落到请求侧返回（或软失败兜底）。
		// 不计账号故障：审核由请求内容触发，不是账号坏了。
		if codearts.IsContentModerationError(err) && s.Store.Settings().ModerationRotateRetry {
			spent++
			if spent >= attempts {
				break
			}
			if err := waitRetry(ctx, moderationRetryWait); err != nil {
				return used, tried, lastErr
			}
			continue
		}
		// 积分耗尽（TM.00001050）：账号侧问题，换号有用。标记该号退出轮转，
		// 继续下一个号（不是直接返回，否则一个没额度的号就会把请求打死）。
		// 2026-12-08 线上：hw086694980251910 剩余积分 0，此前被当 client_request
		// 直接返回，导致「每次都 400 且不换号」。
		//
		// 耗尽号会被立即停用并从 NextAccount 的候选里排除，因此换号不消耗
		// MaxRetries 的次数预算 —— 一直换到账号池里没有可用账号（NextAccount
		// 返回 nil）才停。2026-12-29 线上：13 个号里 12 个耗尽，MaxRetries=3
		// 打满后还剩有额度的号没轮到，客户端拿到 400。
		if codearts.IsCreditExhausted(err) {
			s.Store.MarkCreditExhausted(acct.ID, err.Error())
			s.persist()
			exhaustedSwaps++
			// 兜底：正常情况下耗尽号已被停用，NextAccount 不会再选中它，
			// 这里防止标记异常（如账号未被成功停用）时死循环。
			if exhaustedSwaps > len(accts) {
				break
			}
			continue
		}
		// 请求本身非法（参数越界 / 模型未注册 / tools 超长）：换哪个账号都一样，
		// 不是账号故障。计入失败会让任意客户端发错一次参数就把健康账号标成 error，
		// 还会累加 failures 触发熔断。直接返回，让客户端去改请求。
		if codearts.IsClientRequestError(err) {
			return used, tried, lastErr
		}
		s.Store.MarkAccountResult(acct.ID, false, err.Error())
		spent++
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("全部账号均不可用")
	}
	return used, tried, lastErr
}

// rewriteModel 把请求体里的 model 换成解析后的上游模型 ID。
//
// 其余字段原样保留，避免丢失 tools / response_format 等上游已支持的能力。
func rewriteModel(body []byte, model string, stream bool) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	mb, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	m["model"] = mb
	sb, err := json.Marshal(stream)
	if err != nil {
		return nil, err
	}
	m["stream"] = sb
	return json.Marshal(m)
}

// rewriteStream 只改写请求体里的 stream 字段。
func rewriteStream(body []byte, stream bool) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	sb, err := json.Marshal(stream)
	if err != nil {
		return nil, err
	}
	m["stream"] = sb
	return json.Marshal(m)
}

// record 记录一次请求结果。
// attempts 是本次请求实际尝试的账号数（withAccountRetry 的返回值），
// 让日志能区分「一次成功」与「重试 N 次后失败」；ErrClass 由 apierr.Classify 推导，
// 控制台据此按「审核 / 参数 / 登录态 / 临时 / 上游」筛选，不必读错误原文。
func (s *Server) record(key string, acct *codearts.Account, model string, stream bool, status int, start time.Time, inLen, outLen, attempts int, err error) {
	e := store.LogEntry{
		Time:      time.Now().Unix(),
		Key:       codearts.Mask(key),
		Model:     model,
		Stream:    stream,
		Status:    status,
		LatencyMS: time.Since(start).Milliseconds(),
		PromptLen: inLen,
		OutputLen: outLen,
	}
	if acct != nil {
		e.Account = acct.DisplayName()
	}
	if err != nil {
		e.Err = err.Error()
	}
	e.ErrClass = apierr.Classify(err)
	e.Attempts = attempts
	s.Store.Record(e, outLen)
}

// completionLen 统计非流式响应里的输出字符数。
func completionLen(raw []byte) int {
	var resp struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0
	}
	n := 0
	for _, c := range resp.Choices {
		n += len([]rune(c.Message.Content)) + len([]rune(c.Message.ReasoningContent))
	}
	return n
}

// deltaLen 统计一个流式分片里的输出字符数。
func deltaLen(chunk []byte) int {
	var c struct {
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(chunk, &c); err != nil {
		return 0
	}
	n := 0
	for _, ch := range c.Choices {
		n += len([]rune(ch.Delta.Content)) + len([]rune(ch.Delta.ReasoningContent))
	}
	return n
}
