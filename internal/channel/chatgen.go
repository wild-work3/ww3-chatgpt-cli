package channel

// chat.generate —— IPC_CHAT 契约的 chatgpt 实现。
//
// chatgpt 私有约束：
//   - **每轮都重走 sentinel 五步**（token 一次性 + conduit 60s TTL），因此首字天然慢 3~6 秒；
//     这不是实现缺陷，是上游对抗机制决定的（见 docs/协议.md §2）。
//   - **上游自己维护会话历史**：messages 里只取最后一个 user 提示词，多轮靠 conversation_id
//     + parent_message_id 续接（parent 填错模型看不到上一轮的图）。
//   - 无 token 用量：上游 SSE 里没有任何 usage 字段，只有 limits_progress 额度计数。
//     所以 usage 事件只带耗时，stat 的 token 字段写 -1（契约：未上报 ≠ 0）。
//   - 图片（对话里说「画一张…」）**不在 assistant 消息里**，是 role:"tool" 消息的
//     multimodal_text parts[0].asset_pointer。IPC_CHAT 无图片事件，本插件把它放进
//     result 的 images 字段（CLI 负责换真 URL 下载），正文里不伪造链接。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	"github.com/wild-work3/ww3-protocol/chat"
	"github.com/wild-work3/ww3-protocol/jsonl"
	"github.com/wild-work3/ww3-protocol/plugin"
	"github.com/wild-work3/ww3-protocol/stat"
)

// pluginEmit 短别名。
type pluginEmit = plugin.Emit

// lastUserPrompt 取 messages 里最后一个 user 消息的纯文本。
//
// content 可能是 string 或 parts 数组（OpenAI 形状）。图片部件在 chat 通道里忽略
// （要传参考图请用 images.generate 的 images 字段）。
func lastUserPrompt(msgs []chat.ChatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != "user" {
			continue
		}
		switch c := m.Content.(type) {
		case string:
			return strings.TrimSpace(c)
		case []any:
			var b strings.Builder
			for _, p := range c {
				if pm, ok := p.(map[string]any); ok && pm["type"] == "text" {
					if s, ok := pm["text"].(string); ok {
						b.WriteString(s)
					}
				}
			}
			return strings.TrimSpace(b.String())
		case nil:
			return ""
		default:
			if raw, err := json.Marshal(c); err == nil {
				var s string
				if json.Unmarshal(raw, &s) == nil {
					return strings.TrimSpace(s)
				}
			}
			return ""
		}
	}
	return ""
}

// ResolveModel 把 IPC 的 model 剥掉渠道前缀，返回上游模型 slug。
//
// chatgpt 的模型清单不可信（gpt-5-6 / gpt-5-3-mini / auto 都会被静默路由到 gpt-6），
// 所以这里**不校验**模型是否存在，原样透传给上游，由上游裁决；
// 真实路由结果只有 server_ste_metadata.model_slug 能证实。
func ResolveModel(model string) (slug string, ok bool) { return ResolveModelFor(model, ID) }

// ResolveModelFor 是按**本渠道实例前缀**校验的版本（W3-75）。
//
// 必须按实例前缀而不是插件 ID 校验：匿名实例的前缀是 `chatgpt-anon/`，
// 若错用 `chatgpt/` 判定，匿名实例会拒掉自己的模型（或更糟：接受登录实例的模型名，
// 再由上游静默路由，用户以为匿名能生图）。
func ResolveModelFor(model, region string) (slug string, ok bool) {
	region = NormalizeRegion(region)
	if model == "" {
		return "auto", true
	}
	if i := strings.Index(model, "/"); i >= 0 {
		if model[:i] != region {
			return "", false // 非本实例前缀 → 调用方报 model_blocked
		}
		return model[i+1:], true
	}
	return model, true
}

// ChatGenerate 处理 chat.generate：流式转发 ww3 归一事件。
func (ch *Channel) ChatGenerate(ctx context.Context, params jsonl.RawMessage, emit pluginEmit) (json.RawMessage, *jsonl.ErrObj) {
	start := time.Now()
	var req chat.GenerateRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return nil, errf("bad_params", "request", "chat.generate 参数解析失败: %v", err)
	}
	slug, ok := ResolveModel(req.Model)
	if !ok {
		return nil, errf("model_blocked", "model", "模型 %q 不属于 %s 渠道", req.Model, ID)
	}
	prompt := lastUserPrompt(req.Messages)
	if prompt == "" {
		return nil, errf("bad_params", "request", "messages 里没有可用的 user 文本消息（本插件只取最后一个 user 提示词）")
	}
	c, err := ch.Client(ctx, req.AccountUID, req.ChannelConfig)
	if err != nil {
		return nil, mapClientErr(err)
	}
	defer c.Close()

	// 联网搜索：模型名后缀或 reasoning_effort 里的约定开关都不做，
	// 由 channel_config.search 或 model 的 ":search" 后缀触发（显式优于隐式）
	search := false
	if strings.HasSuffix(slug, ":search") {
		search, slug = true, strings.TrimSuffix(slug, ":search")
	}
	// 思考档位（W3-32）：IPC 主契约是 reasoning_effort（主流口径），
	// 兼容早期字段 thinking:bool（true 等同 on），另支持模型名后缀 ":think"。
	//
	// 语义是 **hint 级**：off 不保证上游不思考，on 不保证一定返回 CoT。
	// 上游只认 system_hints:["reason"]；model 字段保持 auto（抓包实证）。
	effort := ""
	switch {
	case req.ReasoningEffort != "":
		effort = req.ReasoningEffort
	case req.Thinking:
		effort = cgpt.EffortOn
	}
	if strings.HasSuffix(slug, ":think") {
		effort, slug = cgpt.EffortOn, strings.TrimSuffix(slug, ":think")
	}
	if c.Cfg.Debug {
		_ = emit("item", map[string]any{"step": "sentinel", "detail": "开始 sentinel 预检（优先消费预取 token）"})
	}

	creq := &cgpt.ChatRequest{
		Prompt:         prompt,
		Model:          slug,
		ConversationID: req.ConversationID,
		Search:         search,
		Effort:         effort,
		Anon:           c.Anon(),
	}

	// 多轮续接（W3-74）：调用方（core）是无状态的，不保证带 conversation_id。
	//
	// **匿名链路不做续接**：`/backend-anon/conversation` 的请求体根本没有
	// conversation_id 字段（上游匿名通道无会话概念，实测），注入了也不生效；
	// 记进去只会让链里堆一批无效条目。所以只在有凭据时启用。
	//
	// 用「除最后一条之外的全部消息」的指纹去链里找上一轮的续接点：
	//   - 命中 ⇒ 带上 conversation_id + parent_message_id，上游接着上一轮说；
	//   - 未命中（首轮 / 客户端裁掉历史 / 换号）⇒ 安静新建会话，绝不回 4xx。
	//
	// 只有在调用方**没显式**给 conversation_id 时才用链：显式给的那是权威。
	var convKey string
	if req.ConversationID == "" && !c.Anon() {
		prefix := historyPrefix(req.Messages)
		convKey = cgpt.FingerprintMessages(c.AccountKey(), prefix)
		if ent, ok := ch.convChain.Lookup(convKey); ok {
			creq.ConversationID = ent.ConvID
			// 哨兵值 ⇒ 先留空，让 Chat 层走 resolveParent 回查会话叶子；
			// 空值会在 parentOf() 里退回 client-created-root（上游自己开新分支）。
			if ent.ParentID != cgpt.ParentResolveSentinel {
				creq.ParentMsgID = ent.ParentID
			}
			if c.Cfg.Debug {
				_ = emit("item", map[string]any{"step": "convchain", "detail": "命中前缀链，续接会话 " + ent.ConvID})
			}
		}
	}

	var lastText, lastReasoning string
	terminated := false
	fail := func(e *jsonl.ErrObj) (json.RawMessage, *jsonl.ErrObj) {
		if !terminated { // 终止只一次（W3-10）
			terminated = true
			_ = emit("error", map[string]any{"kind": e.Kind, "scope": e.Scope,
				"message": e.Message, "retryable": e.Retryable})
		}
		return nil, e
	}

	// 引用标记（<Cite refs={[...]}/>）必须增量剥掉：直接透传会污染下游正文
	cite := &cgpt.CitationFilter{}
	emitText := func(delta string) {
		if out := cite.Write(delta); out != "" {
			_ = emit("text.delta", map[string]string{"content": out})
		}
	}
	res, cerr := c.T.Chat(ctx, creq, func(t *cgpt.Turn) {
		// 正文增量：Turn.Text 是累计值，取后缀
		if s := t.Text; len(s) > len(lastText) && strings.HasPrefix(s, lastText) {
			emitText(s[len(lastText):])
			lastText = s
		} else if s != "" && s != lastText {
			// 上游改写了已发出的前缀（罕见）：整段重发，不猜测差分
			emitText(s)
			lastText = s
		}
		if s := t.Reasoning; len(s) > len(lastReasoning) && strings.HasPrefix(s, lastReasoning) {
			_ = emit("reasoning.delta", map[string]string{"content": s[len(lastReasoning):]})
			lastReasoning = s
		}
	})
	if cerr != nil {
		return fail(mapClientErr(cerr))
	}
	if res == nil || res.Turn == nil {
		return fail(errf("server", "channel", "上游未返回任何内容"))
	}
	if res.Turn.FinishReason == "incomplete" {
		// 流被截断：绝不伪造正常收尾（R36）
		return fail(errf("server", "channel", "上游流被截断（未收到 [DONE]），正文可能不完整"))
	}

	// 放出被引用过滤器扣住的残余，再收尾
	if tail := cite.Flush(); tail != "" {
		_ = emit("text.delta", map[string]string{"content": tail})
	}

	// 把本轮续接点落进前缀链（W3-74）。
	//
	// **键 = 本轮请求的全部消息（含最后一条 user）+ 本轮回复正文**，而不是
	// 「前缀 + 回复」——因为下一轮查链时算的是「除最后一条 user 之外的全部分」：
	// 它恰好就是「本轮全部消息 + 本轮回复」。两边口径必须逐字一致，否则永远命不中
	// （实测踩过：首轮只有一条 user，前缀为空 ⇒ 写进去的键与下一轮查的键差一条消息）。
	//
	// 只有走到这里（流正常收尾、未截断）才记：截断/失败的一轮绝不能当续接点。
	// convKey 为空 = 调用方显式给了 conversation_id，不归链管。
	//
	// parentID 取不到时**存空串以外的哨兵**：上游流式回复只给 conversation_id，
	// assistant 消息 id 常拿不到（实测为空），于是 ParentUsed 是
	// "client-created-root"。不能因此放弃整条链——那样多轮永远摸不上；
	// 改为用 ParentResolveSentinel 标记，下一轮命中后会走 resolveParent 回查会话叶子
	// （零配额 GET，见 chat.go 的注释）。
	if convKey != "" && res.Turn.ConversationID != "" && !c.Anon() {
		parent := res.Turn.AssistantID
		if parent == "" {
			parent = cgpt.ParentResolveSentinel // 下一轮触发 resolveParent 回查
		}
		through := make([]cgpt.HistoryMsg, 0, len(req.Messages)+1)
		for _, m := range req.Messages {
			through = append(through, cgpt.HistoryMsg{Role: m.Role, Text: msgText(m)})
		}
		through = append(through, cgpt.HistoryMsg{Role: "assistant", Text: res.Turn.Text})
		ch.convChain.Put(cgpt.FingerprintMessages(c.AccountKey(), through),
			res.Turn.ConversationID, parent)
	}

	// 正常收尾：finish_reason → usage → completed（终止只一次）
	_ = emit("finish_reason", map[string]string{"reason": "stop"})
	timeMs := time.Since(start).Milliseconds()
	usage := map[string]any{
		"time_ms":        timeMs,
		"first_token_ms": res.Turn.FirstTokenMs,
		// token 用量上游不提供：不写 0（契约：null/缺省 = 未提供 ≠ 0）
	}
	_ = emit("usage", usage)
	_ = emit("completed", map[string]any{})

	// result 里带会话信息与图片指针（CLI 据此续轮 / 下载图片）
	out := map[string]any{
		"conversation_id": res.Turn.ConversationID,
		"message_id":      res.Turn.AssistantID,
		// parent_message_id：下一轮的接续点（= 本轮 assistant id）；core 可显式回传
		"parent_message_id": res.ParentUsed,
		"parent_auto":       res.ParentAuto,
		"model":             res.Turn.ModelSlug,
		"plan_type":         res.Turn.PlanType,
		"search":            res.Turn.Search,
		"time_ms":           timeMs,
		"first_token_ms":    res.Turn.FirstTokenMs,
		"sentinel_ms":       res.SentinelMs,
		"frames":            res.Turn.Frames,
		// thinking 的客观证据：turn_use_case=thinking 且 model_slug=gpt-6-t-mini。
		// effort 是请求档位，thought 是实际是否出了 CoT（两者可不一致，hint 级语义）。
		"effort":           cgpt.NormalizeEffort(effort),
		"thought":          len(res.Turn.Reasoning) > 0,
		"turn_use_case":    res.Turn.TurnUseCase,
		"cot_version":      res.Turn.CotVersion,
		"reasoning_chars":  len([]rune(res.Turn.Reasoning)),
		"reasoning_recap":  res.Turn.ReasoningRecap,
		"reasoning_titles": res.Turn.ReasoningTitles,
	}
	if res.Turn.Title != "" {
		out["title"] = res.Turn.Title
	}
	if len(res.Turn.Images) > 0 {
		out["images"] = res.Turn.Images
	}
	if len(res.Turn.Limits) > 0 {
		out["limits"] = res.Turn.Limits
	}
	ch.Record(stat.Record{
		Kind: "chat", Account: req.AccountUID, Model: ch.Prefix() + slug, OK: true,
		TimeMs: int(timeMs), FirstTokenMs: int(res.Turn.FirstTokenMs),
		PromptTokens: -1, CompletionTokens: -1, TotalTokens: -1, CachedTokens: -1,
	})
	return mustJSON(out), nil
}

// mapClientErr 内核错误 → ww3 ErrObj。
func mapClientErr(err error) *jsonl.ErrObj {
	kind, scope := cgpt.KindAndScope(err)
	e := &jsonl.ErrObj{Kind: kind, Scope: scope, Message: err.Error()}
	if ce, ok := err.(*cgpt.Error); ok {
		if ce.Code.Retryable() {
			e.Retryable = boolPtr(true)
		}
		if ce.Detail != "" {
			e.Cause = ce.Detail
		}
		if ce.HTTPStatus > 0 {
			e.Message = fmt.Sprintf("[HTTP %d] %s", ce.HTTPStatus, ce.Message)
		}
	}
	return e
}

// msgText 提取一条消息的纯文本（与 lastUserPrompt 同口径，但支持所有角色）。
//
// 前端/客户端重放历史时同一段文本可能写成 `content:"…"` 或
// `content:[{type:"text",text:"…"}]`；不统一就会让前缀指纹永远不命中。
func msgText(m chat.ChatMessage) string {
	switch c := m.Content.(type) {
	case string:
		return strings.TrimSpace(c)
	case []any:
		var b strings.Builder
		for _, p := range c {
			if pm, ok := p.(map[string]any); ok && pm["type"] == "text" {
				if s, ok := pm["text"].(string); ok {
					b.WriteString(s)
				}
			}
		}
		return strings.TrimSpace(b.String())
	case nil:
		return ""
	default:
		if raw, err := json.Marshal(c); err == nil {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
}

// historyPrefix 返回「除最后一条 user 之外」的规范化历史（前缀链的键）。
//
// 为什么要排除最后一条：它就是本轮的新提问；而下一轮客户端重放历史时，
// 本轮提问会变成「前缀」的一部分，本轮回复则插在它后面。所以键的口径必须与
// 「下一轮看到的历史前缀」一致（见 convchain.go 顶部说明）。
func historyPrefix(msgs []chat.ChatMessage) []cgpt.HistoryMsg {
	lastUser := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			lastUser = i
			break
		}
	}
	out := make([]cgpt.HistoryMsg, 0, len(msgs))
	for i, m := range msgs {
		if i == lastUser {
			continue
		}
		out = append(out, cgpt.HistoryMsg{Role: m.Role, Text: msgText(m)})
	}
	return out
}
