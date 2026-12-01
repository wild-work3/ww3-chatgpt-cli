package cgpt

// 对话主链路：每轮 5 步，缺一不可。
//
//	1. GET /                                              拿 data-build（sentinel p 的 [6] 字段）
//	2. POST /backend-api/sentinel/chat-requirements/prepare   拿 prepare_token + PoW + dx
//	3. POST …/finalize                                    交 PoW + Turnstile，换一次性 token
//	4. POST /backend-api/f/conversation/prepare            拿 conduit（60 秒 TTL）
//	5. POST /backend-api/f/conversation                    唯一消耗配额的一步
//
// 为什么每轮都要重走：sentinel token **一次性**，复用直接 403
// `{"detail":"Unusual activity has been detected from your device. Try again later."}`。
// conduit 更短命（60 秒），且每轮响应头里还会下发新的。
//
// 登录与匿名只差四处（算法层完全同构）：
//   - sentinel base path：/backend-api/ vs /backend-anon/
//   - 对话端点：/backend-api/f/conversation（需 conduit 两段式）
//     vs /backend-anon/conversation（无前置）
//   - 认证头：Bearer + chatgpt-account-id + oai-did
//   - SSE 帧形状：JSON Patch 增量 vs 每帧完整 message

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// 对话端点。
const (
	PathFConversationPrepare = "/backend-api/f/conversation/prepare"
	PathFConversation        = "/backend-api/f/conversation"
	PathAnonConversation     = "/backend-anon/conversation"
)

// ChatRequest 是一次对话请求（内核层形状，不是 IPC 形状）。
type ChatRequest struct {
	Prompt         string
	Model          string // 缺省 "auto"
	ConversationID string // 空=新对话
	ParentMsgID    string // 续轮时必须是上一轮 assistant 消息 id
	// Timezone / TimezoneOffsetMin 要与 sentinel token 里的浏览器时区自洽
	Timezone        string
	TimezoneOffsetM int
	// Search 触发联网搜索（system_hints:["search"] + "@Web search " 前缀）
	Search bool
	// Effort 是思考档位（W3-32 统一契约，值域由本渠道声明为 off|auto|on）：
	//   off  —— 不要求思考（**不保证**上游真的不思考：本渠道无强制关闭手段）
	//   auto —— 缺省，交给上游自决（= 与浏览器默认行为一致，不发 reason 提示）
	//   on   —— 显式要求思考（system_hints:["reason"]），**不保证**上游一定返回 CoT
	// 空串等同 auto。语义是 hint 级，不是开关。
	//
	// 上游据此把 auto 路由到 gpt-6-t-mini 并把 turn_use_case 标成 thinking；
	// 代价：首字 8~22 秒（实测 7817/21635ms vs 非思考 3607ms）+ 消耗 reason 额度。
	// 注意它**不是**改 model 字段——抓包里 model 始终是 auto。
	Effort string
	// Attachments 是已上传的参考图（1~N 张）
	Attachments []Attachment
	// Anon 走匿名链路
	Anon bool
}

// Attachment 是已上传到上游的一张图（消息体里的 image_asset_pointer）。
type Attachment struct {
	FileID    string `json:"file_id"` // file_…
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	SizeBytes int64  `json:"size_bytes"`
	MimeType  string `json:"mime_type"`
	Name      string `json:"name"`
}

// TurnResult 是一轮的结果（含 sentinel 诊断信息，供 --verbose）。
type TurnResult struct {
	*Turn
	Sentinel *Sentinel
	// Elapsed 总耗时 / SentinelMs 预检耗时（首字慢的主因）
	Elapsed    time.Duration
	SentinelMs int64
	Conduit    string
	// ConduitMs 是 /f/conversation/prepare 那一步的耗时（登录链路独有）
	ConduitMs int64
	// FirstByteMs 是从发对话请求到第一个 SSE 帧的耗时（上游推理前摇）
	FirstByteMs int64
	// ParentUsed 本轮实际用的 parent_message_id
	ParentUsed string
	// ParentAuto 是否由 resolveParent 自动推断（而非调用方指定）
	ParentAuto bool
	// ParentErr 自动推断失败的原因（已降级为 client-created-root）
	ParentErr string
}

// Chat 执行一轮完整对话。
//
// emit 是流式回调（可为 nil）：收到正文增量时调用，用于 CLI 边收边打。
// **出错即返回错误，不重试**——重试归 core/上层（W3-09 插件不得私自重试）。
func (t *Transport) Chat(ctx context.Context, req *ChatRequest, emit func(*Turn)) (*TurnResult, error) {
	if req.Model == "" {
		req.Model = "auto"
	}
	if req.Timezone == "" {
		req.Timezone, req.TimezoneOffsetM = "Asia/Shanghai", -480
	}
	t0 := time.Now()
	res := &TurnResult{}

	// 0 续轮未给 parent → 回查会话详情拿当前分支叶子（零配额）
	//
	// 匿名链路没有会话概念，跳过。查询失败只降级不报错：
	// 宁可让上游自己开新分支，也不要因为一次只读请求失败就发不出对话。
	if !req.Anon && req.ConversationID != "" && req.ParentMsgID == "" {
		if tip, perr := t.resolveParent(req.ConversationID); perr == nil && tip != "" {
			req.ParentMsgID, res.ParentAuto = tip, true
		} else if perr != nil {
			res.ParentErr = perr.Error()
		}
	}
	res.ParentUsed = parentOf(req)

	// 1~3 sentinel（零配额）
	sen, err := t.RunSentinel(req.Anon)
	if err != nil {
		return res, err
	}
	res.Sentinel = sen
	res.SentinelMs = time.Since(t0).Milliseconds()

	prompt := req.Prompt
	if req.Search {
		prompt = "@Web search " + prompt
	}
	traceID := NewUUID()

	if req.Anon {
		// 匿名链路：一步到位，无 conduit
		pfDone := t.prefetchAsync(true)
		turn, err := t.sendAnon(ctx, req, prompt, traceID, sen, emit)
		res.Turn = turn
		waitPrefetch(pfDone)
		res.Elapsed = time.Since(t0)
		return res, err
	}

	// 4 prepare 拿 conduit（零配额）
	t0c := time.Now()
	conduit, err := t.prepareConduit(req, prompt, traceID, sen.ReqToken)
	res.ConduitMs = time.Since(t0c).Milliseconds()
	if err != nil {
		return res, err
	}
	res.Conduit = conduit

	// 4.5 并行预取下一轮 token（复刻真实网页：抓包显示对话请求发出后 1 秒，
	// 流还没结束就已完成下一轮 finalize）。用独立 context，不随本轮取消而取消。
	pfDone := t.prefetchAsync(req.Anon)

	// 5 真发（唯一消耗配额）
	turn, err := t.sendAuth(ctx, req, prompt, traceID, conduit, sen, emit)
	res.Turn = turn
	// CLI 是一进程一请求，不等预取就退出会白跑一次
	waitPrefetch(pfDone)
	res.Elapsed = time.Since(t0)
	return res, err
}

// waitPrefetch 等后台预取完成（最多 15 秒）。
//
// 为什么必须等：CLI 形态下进程发完结果就退出，后台 goroutine 会被直接杀掉，
// 预取的 token 根本没机会落盘；流式正文通常已经跑了 10 秒以上，预取早已完成，
// 这里的等待几乎不耗时。
func waitPrefetch(done <-chan struct{}) {
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(15 * time.Second):
	}
}

// prefetchAsync 后台跑一遍完整 sentinel 并把 token 落盘。
//
// 为什么不跟着本轮 ctx：本轮可能被 Ctrl-C 取消，但预取本身仍有用（下次调用直接用），
// 所以用独立 context 脱钩。返回的 chan 在完成时关闭（nil = 未启用）。
func (t *Transport) prefetchAsync(anon bool) <-chan struct{} {
	if !t.Prefetch || t.CacheKey == "" || t.DataDir == "" {
		return nil
	}
	// 已有未过期的缓存就不重复预取（避免浪费一次零配额往返）
	if t.hasFreshToken() {
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }() // 预取失败不影响主流程
		s, err := t.runSentinelFull(anon)
		if err != nil || s == nil || s.ReqToken == "" {
			return
		}
		t.storeTokenCache(anon, s)
	}()
	return done
}

// hasFreshToken 判断是否已有可用的预取 token（只查不看，不消费）。
func (t *Transport) hasFreshToken() bool {
	p := t.tokenCachePath()
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	if err != nil {
		return false
	}
	return time.Since(st.ModTime()) < TokenMaxAge*time.Second
}

// PrepareConduit 公开的 conduit 预取（conv-stop 等控制操作用）。
//
// conduit 只有 60 秒寿命、每轮不同，所以要现取现用；调用方拿到后立即用。
// 内部先跑一遍 sentinel（prepare 需要 requirements token）。
func (t *Transport) PrepareConduit(convID string) (string, error) {
	sen, err := t.RunSentinel(false)
	if err != nil {
		return "", err
	}
	req := &ChatRequest{Model: "auto", ConversationID: convID,
		Timezone: "Asia/Shanghai", TimezoneOffsetM: -480}
	return t.prepareConduit(req, "", NewUUID(), sen.ReqToken)
}

// prepareConduit 调 /f/conversation/prepare 拿 conduit_token。
//
// 两种 dispatch 上游都接受：
//
//	debounced + composer_editor_state + partial_query  打字防抖（本项目用这个）
//	immediate + context_change + 无 partial_query      上下文变化
//
// 带参考图时多一个 attachment_mime_types（上游据此预热多模态通道）。
func (t *Transport) prepareConduit(req *ChatRequest, prompt, traceID, reqToken string) (string, error) {
	pq := map[string]any{
		"author":  map[string]any{"role": "user"},
		"content": map[string]any{"content_type": "text", "parts": []string{Trunc(prompt, 200)}},
		"id":      NewUUID(),
	}
	if len(req.Attachments) > 0 {
		pq["content"] = map[string]any{"content_type": "multimodal_text", "parts": partsOfAttachments(req.Attachments, prompt)}
	}
	body := map[string]any{
		"client_prepare_state":    "sent",
		"action":                  "next",
		"model":                   req.Model,
		"parent_message_id":       parentOf(req),
		"timezone":                req.Timezone,
		"timezone_offset_min":     req.TimezoneOffsetM,
		"is_do_not_remember":      false,
		"local_function_names":    []string{"local.continue_in_work"},
		"partial_query":           pq,
		"client_prepare_dispatch": "debounced",
		"client_prepare_source":   "composer_editor_state",
	}
	if req.ConversationID != "" {
		body["conversation_id"] = req.ConversationID
	}
	if hints := req.systemHints(); len(hints) > 0 {
		body["system_hints"] = hints
	}
	if len(req.Attachments) > 0 {
		mt := make([]string, 0, len(req.Attachments))
		for _, a := range req.Attachments {
			if a.MimeType != "" {
				mt = append(mt, a.MimeType)
			}
		}
		if len(mt) > 0 {
			body["attachment_mime_types"] = mt
		}
	}
	extra := map[string]string{
		"content-type":                            "application/json",
		"x-oai-turn-trace-id":                     traceID,
		"openai-sentinel-chat-requirements-token": reqToken,
	}
	st, m, raw, err := t.DoJSON("POST", PathFConversationPrepare, body, extra)
	if err != nil {
		return "", err
	}
	if st != 200 {
		return "", StatusError("POST", PathFConversationPrepare, st, raw)
	}
	conduit, _ := m["conduit_token"].(string)
	if conduit == "" {
		return "", NewErr(CUpstream, "conversation/prepare 未下发 conduit_token: %s", Trunc(string(raw), 400))
	}
	return conduit, nil
}

// sendAuth 发登录链路对话（f/conversation + conduit）。
func (t *Transport) sendAuth(ctx context.Context, req *ChatRequest, prompt, traceID, conduit string, sen *Sentinel, emit func(*Turn)) (*Turn, error) {
	body := t.conversationBody(req, prompt)
	extra := map[string]string{
		"content-type":                            "application/json",
		"accept":                                  "*/*",
		"x-conduit-token":                         conduit,
		"x-oai-turn-trace-id":                     traceID,
		"x-openai-web-sse-compression":            "gzip",
		"openai-sentinel-chat-requirements-token": sen.ReqToken,
	}
	if sen.Proof != "" {
		extra["openai-sentinel-proof-token"] = sen.Proof
	}
	if sen.Turnstile != "" {
		extra["openai-sentinel-turnstile-token"] = sen.Turnstile
	}
	return t.streamTurn(ctx, PathFConversation, body, extra, emit)
}

// sendAnon 发匿名链路对话（/backend-anon/conversation，无 conduit）。
//
// 与登录链路的差异只有：端点、无 conduit、无 turn_attribution/client_contextual_info/
// local_function_names/client_prepare_state/genui_state_snapshots、时区固定美西。
// sentinel 三头照样要带（token 同样一次性）。
func (t *Transport) sendAnon(ctx context.Context, req *ChatRequest, prompt, traceID string, sen *Sentinel, emit func(*Turn)) (*Turn, error) {
	body := t.conversationBody(req, prompt)
	delete(body, "turn_attribution")
	delete(body, "client_contextual_info")
	delete(body, "local_function_names")
	delete(body, "client_prepare_state")
	delete(body, "genui_state_snapshots")
	body["timezone"] = "America/Los_Angeles"
	body["timezone_offset_min"] = -480
	extra := map[string]string{
		"content-type":        "application/json",
		"accept":              "*/*",
		"x-oai-turn-trace-id": traceID,
		"openai-sentinel-chat-requirements-token": sen.ReqToken,
	}
	if sen.Proof != "" {
		extra["openai-sentinel-proof-token"] = sen.Proof
	}
	if sen.Turnstile != "" {
		extra["openai-sentinel-turnstile-token"] = sen.Turnstile
	}
	return t.streamTurn(ctx, PathAnonConversation, body, extra, emit)
}

// conversationBody 构造 f/conversation 的请求体（21 字段，与真实网页对齐）。
func (t *Transport) conversationBody(req *ChatRequest, prompt string) map[string]any {
	msgID := NewUUID()
	var content map[string]any
	if len(req.Attachments) > 0 {
		content = map[string]any{"content_type": "multimodal_text", "parts": partsOfAttachments(req.Attachments, prompt)}
	} else {
		content = map[string]any{"content_type": "text", "parts": []string{prompt}}
	}
	msg := map[string]any{
		"author":      map[string]any{"metadata": map[string]any{}, "name": nil, "role": "user"},
		"channel":     nil,
		"content":     content,
		"create_time": float64(time.Now().UnixMilli()) / 1000,
		"end_turn":    nil,
		"id":          msgID,
		"metadata": map[string]any{
			"automation_creation_attribution": map[string]any{"origin": "conversation", "flow_id": msgID},
		},
		"recipient": "all", "status": "finished_successfully", "update_time": nil, "weight": 1,
	}
	if len(req.Attachments) > 0 {
		// metadata.attachments 是并列第二份清单（上游据此显示文件名/库 ID）
		atts := make([]map[string]any, 0, len(req.Attachments))
		for _, a := range req.Attachments {
			atts = append(atts, map[string]any{
				"id": a.FileID, "name": a.Name, "mime_type": a.MimeType,
				"size": a.SizeBytes, "width": a.Width, "height": a.Height,
			})
		}
		msg["metadata"].(map[string]any)["attachments"] = atts
		msg["metadata"].(map[string]any)["file_upload_slot_prefetch_attribution"] = map[string]any{
			"actual_path": "mixed", "reason": "mixed",
		}
	}
	if hints := req.systemHints(); len(hints) > 0 {
		msg["metadata"].(map[string]any)["system_hints"] = hints
	}
	if req.Search {
		// 搜索的 @Web search 前缀要有 custom_symbol_offsets 与之对齐（11 字符），
		// 思考的 ["reason"] 则**不带** serialization_metadata（抓包实证）。
		msg["metadata"].(map[string]any)["serialization_metadata"] = map[string]any{
			"render_format": "markdown",
			"custom_symbol_offsets": []map[string]any{{
				"id": "search", "symbol": "ecosystemMention", "startIndex": 0, "endIndex": 11,
			}},
		}
	}
	body := map[string]any{
		"turn_attribution":    map[string]any{"turn_trigger": "composer"},
		"action":              "next",
		"model":               req.Model,
		"parent_message_id":   parentOf(req),
		"timezone":            req.Timezone,
		"timezone_offset_min": req.TimezoneOffsetM,
		"is_do_not_remember":  false,
		"client_contextual_info": map[string]any{
			"app_name": "chatgpt.com", "app_surface": "codex_browser",
			"has_web_push_capabilities": true, "web_push_notification_permission": "default",
		},
		"local_function_names":  []string{"local.continue_in_work"},
		"messages":              []any{msg},
		"supported_encodings":   []string{"v1"},
		"genui_state_snapshots": []any{},
		"client_prepare_state":  "success",
	}
	if req.ConversationID != "" {
		body["conversation_id"] = req.ConversationID
	}
	// 顶层 system_hints 与 messages[0].metadata.system_hints 必须**两处都写**。
	// 2026-10 抓包实证：search 与 reason 两个开关都是双写（只写一处上游不认）。
	if hints := req.systemHints(); len(hints) > 0 {
		body["system_hints"] = hints
	}
	return body
}

// streamTurn 发请求并流式解析，边收边 emit。
func (t *Transport) streamTurn(ctx context.Context, path string, body map[string]any, extra map[string]string, emit func(*Turn)) (*Turn, error) {
	raw, _ := json.Marshal(body)
	resp, err := t.OpenStreamIdle(path, raw, extra, DefaultIdleTimeout)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return nil, StatusError("POST", path, resp.StatusCode, b)
	}
	var payloads []string
	var acc *Turn
	t0 := time.Now()
	var firstAt time.Duration
	dump := os.Getenv("WW3_DUMP") != "" // 排障：把原始 SSE 帧打到 stderr（含正文，勿在生产开）
	err = ReadSSE(resp, func(p string) error {
		if dump {
			fmt.Fprintf(os.Stderr, "[sse] %s\n", Trunc(p, 400))
		}
		payloads = append(payloads, p)
		// 增量回调：每帧重解析一次（帧数几十个，成本可忽略，换来实现简单）
		cur := ParseTurn(payloads)
		if firstAt == 0 && cur.Text != "" {
			firstAt = time.Since(t0)
		}
		acc = cur
		if emit != nil {
			emit(cur)
		}
		return nil
	})
	if err != nil {
		// 流中断：已有部分正文也不能当成功（R36）
		if acc != nil {
			acc.FinishReason = "incomplete"
		}
		return acc, err
	}
	if acc == nil {
		acc = ParseTurn(payloads)
	}
	acc.Frames = len(payloads)
	acc.FirstTokenMs = firstAt.Milliseconds()
	return acc, nil
}

// EffortOff / EffortAuto / EffortOn 本渠道声明的三个思考档位（W3-32）。
//
// 跨渠道唯一通用值是 off；auto 与 on 是本渠道特定枚举（free 号没有 low/high 分档，
// 11 个模型的 thinking_efforts 全是 []、configurable_thinking_effort 全是 false，
// settings/user 的 backend_reasoning_effort 也只有 ["instant"]）。
const (
	EffortOff  = "off"
	EffortAuto = "auto"
	EffortOn   = "on"
)

// Efforts 是本渠道对 models.list 声明的档位表（面板下拉框据此生成）。
func Efforts() []string { return []string{EffortOff, EffortAuto, EffortOn} }

// NormalizeEffort 把任意入参归一成三个档位之一。
//
// 兼容映射（不报错，因为下游可能按别家枚举发）：low/medium/high/xhigh/max/true → on；
// none/false/disabled → off；空/auto/其他未知 → auto（交给上游自决，最安全）。
func NormalizeEffort(e string) string {
	switch strings.ToLower(strings.TrimSpace(e)) {
	case EffortOff, "none", "false", "disabled", "no":
		return EffortOff
	case "on", "true", "yes", "low", "medium", "high", "xhigh", "max", "minimal", "ultra":
		return EffortOn
	}
	return EffortAuto
}

// wantsReason 报告是否显式要求思考（只有 on 才发 system_hints:["reason"]）。
func (req *ChatRequest) wantsReason() bool {
	return NormalizeEffort(req.Effort) == EffortOn
}

// systemHints 返回 system_hints 数组。
//
// 抓包实证只有两种取值：["search"]（联网）与 ["reason"]（思考），且两处同值
// （prepare body 与 messages[0].metadata）。两者同时要求时的组合值未经抓包验证，
// 这里按 ["search","reason"] 发出——上游若不认会回显在 error 里，不会静默错路由。
func (req *ChatRequest) systemHints() []string {
	reason := req.wantsReason()
	switch {
	case req.Search && reason:
		return []string{"search", "reason"}
	case req.Search:
		return []string{"search"}
	case reason:
		return []string{"reason"}
	}
	return nil
}

// parentOf 返回 parent_message_id。
//
// 新对话是固定哨兵 "client-created-root"；续轮必须是上一轮 assistant 消息 id
// （填错模型看不到上一轮的图）。
func parentOf(req *ChatRequest) string {
	if req.ParentMsgID != "" {
		return req.ParentMsgID
	}
	return "client-created-root"
}

// resolveParent 在续轮未给 parent 时自动取当前分支叶子。
//
// 为什么需要：上游的会话是**树**，续轮必须指出接在哪条消息后面。
// 真实网页从本地 state 里拿；CLI 是无状态的，只能回查一次会话详情
// （`current_node` 就是树叶子，零配额）。
//
// 调用前提：ConversationID != "" 且 ParentMsgID == ""。
// 查询失败不报错（降级为 client-created-root，让上游自己开新分支），
// 但会在 AutoParentErr 里留痕，CLI 用 warn 事件告知。
func (t *Transport) resolveParent(convID string) (string, error) {
	d, err := t.ConvGet(convID, 50)
	if err != nil {
		return "", err
	}
	if tip := ConvTip(d); tip != "" {
		return tip, nil
	}
	return "", NewErr(CUsage, "会话 %s 里找不到可续接的消息（可能为空会话）", convID)
}

// partsOfAttachments 把附件 + 文本拼成 multimodal_text 的 parts。
//
// 形状固定：N 个 image_asset_pointer 在前，文本串在最后。
// **asset_pointer 用 sediment://**，不是 file-service://（后者已不再被接受）。
func partsOfAttachments(atts []Attachment, prompt string) []any {
	out := make([]any, 0, len(atts)+1)
	for _, a := range atts {
		out = append(out, map[string]any{
			"content_type":  "image_asset_pointer",
			"asset_pointer": "sediment://" + a.FileID,
			"width":         a.Width,
			"height":        a.Height,
			"size_bytes":    a.SizeBytes,
		})
	}
	return append(out, prompt)
}

// ErrSentinelDrift 是「上游对抗算法可能已升级」的哨兵错误。
//
// 触发条件（任一）：dx 出现未知 opcode、prepare 响应键集变化、
// difficulty 位宽变化、data-build 变化后 PoW/VM 失败。
func ErrSentinelDrift(format string, a ...any) *Error {
	return &Error{Code: CNotProven, Message: fmt.Sprintf(format, a...), ErrCode: "sentinel_drift"}
}

// JoinLines 便于把多帧 payload 落盘（调试用）。
func JoinLines(ps []string) string { return strings.Join(ps, "\n") }
