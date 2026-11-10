package cgpt

// 登录链路 SSE 解析：与匿名链路形状不同，是本项目最容易静默漏内容的地方。
//
//	匿名 /backend-anon/conversation：每帧是**完整 message 对象**，
//	  取「最后一个非空 parts[0]」即正文。
//	登录 /backend-api/f/conversation：**首个完整 message + 后续 JSON Patch 增量**，
//	  只认完整对象会丢掉后半段正文（实测第一版只解出「Hello. What can」半句）。
//
// 另两个陷阱：
//   - patch 数组可能带 {"o":"patch","v":[...]} 包裹，也可能直接是 {"v":[...]}；
//     只判 o=="patch" 会静默丢帧。
//   - 可见 assistant 消息有三道过滤（role/recipient/channel + 隐藏标记），
//     否则会把 system/context/推理消息当成正文。

import (
	"encoding/json"
	"fmt"
	"strings"
)

// VisibleAssistant 复刻 chatgpt2api 的 is_visible_assistant_message。
//
// 工具调用消息 recipient 不是 "all"（如 t2uay3k.sj1i4kz），
// 推理消息 channel 是 "analysis"，二者都不是正文。
func VisibleAssistant(m map[string]any) bool {
	if m == nil {
		return false
	}
	a, ok := m["author"].(map[string]any)
	if !ok || a["role"] != "assistant" {
		return false
	}
	if md, ok := m["metadata"].(map[string]any); ok {
		if md["is_visually_hidden_from_conversation"] == true {
			return false
		}
	}
	if rc, ok := m["recipient"].(string); ok && rc != "" && rc != "all" {
		return false
	}
	if ch, ok := m["channel"].(string); ok && ch != "" && ch != "final" {
		return false
	}
	return true
}

// PartsText 取 content.parts 里的纯文本（非字符串元素忽略）。
func PartsText(m map[string]any) string {
	c, ok := m["content"].(map[string]any)
	if !ok {
		return ""
	}
	ps, ok := c["parts"].([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, p := range ps {
		if s, ok := p.(string); ok {
			b.WriteString(s)
		}
	}
	return b.String()
}

// ImagesOf 取消息里的图片指针（role=tool + multimodal_text 的 parts[0]）。
//
// 图片**不在** assistant 消息里：它是 role:"tool" + content_type:"multimodal_text"
// + parts[0].asset_pointer="sediment://file_…"，且 recipient:"all"、channel:"commentary"。
func ImagesOf(m map[string]any) []ImageRef {
	c, ok := m["content"].(map[string]any)
	if !ok {
		return nil
	}
	if ct, _ := c["content_type"].(string); ct != "multimodal_text" && ct != "image_asset_pointer" {
		return nil
	}
	ps, ok := c["parts"].([]any)
	if !ok {
		return nil
	}
	var out []ImageRef
	for _, p := range ps {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		if ct, _ := pm["content_type"].(string); ct != "image_asset_pointer" {
			continue
		}
		ptr, _ := pm["asset_pointer"].(string)
		if ptr == "" {
			continue
		}
		r := ImageRef{Pointer: ptr, MimeType: str(pm["mime_type"]), SizeBytes: i64(pm["size_bytes"])}
		r.Width, r.Height = int(i64(pm["width"])), int(i64(pm["height"]))
		// 生成元数据（便于 CLI 展示与排障）
		if md, ok := pm["metadata"].(map[string]any); ok {
			if g, ok := md["generation"].(map[string]any); ok {
				r.GenSize = str(g["gen_size"])
				r.GenID = str(g["gen_id"])
				r.Orientation = str(g["orientation"])
			}
			if d, ok := md["dalle"].(map[string]any); ok && r.GenID == "" {
				r.GenID = str(d["gen_id"])
			}
		}
		out = append(out, r)
	}
	return out
}

// ApplyReasoning 按 thoughts 语义处理一帧，返回更新后的思考正文。
//
// 上游形状（2026-10 抓包实证，两种帧都要认）：
//
//	完整消息：{"v":{"message":{"content":{"content_type":"thoughts",
//	           "thoughts":[{"summary":"构思故事框架","content":"我会把它设计成…",
//	                          "chunks":[],"finished":true}]}}}}
//	增量 patch：{"p":"","o":"patch","v":[{"p":"/message/content/thoughts",
//	           "o":"append","v":[{...同上...}]}]}
//
// 另有收尾帧用 summary 承载合并标题且 content 为空串（"构思故事框架并完善设定冲突"），
// 这种**不计入正文**，否则会出现重复标题串。
func ApplyReasoning(ev map[string]any, acc string) string {
	var b strings.Builder
	b.WriteString(acc)
	walkThoughts(ev, func(full bool, text string, _ []string) {
		if text == "" {
			return
		}
		if full { // 完整 message 是替换语义
			b.Reset()
			b.WriteString(text)
			return
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(text)
	})
	return b.String()
}

// ApplyTitles 把一帧里的思考小标题（summary）追加到 acc（去重、保序）。
func ApplyTitles(ev map[string]any, acc []string) []string {
	walkThoughts(ev, func(_ bool, _ string, titles []string) {
		for _, s := range titles {
			if !containsStr(acc, s) {
				acc = append(acc, s)
			}
		}
	})
	return acc
}

// walkThoughts 遍历一帧里所有 thoughts 片段（两种帧形状都要认）。
//
// fn 的 full=true 表示「完整 message」（替换语义），false 表示增量 patch（追加语义）。
func walkThoughts(ev map[string]any, fn func(full bool, text string, titles []string)) {
	if ev == nil {
		return
	}
	// 完整 message（顶层或 v 下）
	for _, cand := range []any{ev, ev["v"]} {
		cm, ok := cand.(map[string]any)
		if !ok {
			continue
		}
		m, ok := cm["message"].(map[string]any)
		if !ok {
			continue
		}
		c, ok := m["content"].(map[string]any)
		if !ok {
			continue
		}
		if ct, _ := c["content_type"].(string); ct != "thoughts" {
			continue
		}
		fn(true, thoughtsOfAny(c["thoughts"]), titlesOfAny(c["thoughts"]))
		return
	}
	// 增量 patch（/message/content/thoughts append）
	if p, _ := ev["p"].(string); p == "/message/content/thoughts" && ev["o"] == "append" {
		fn(false, thoughtsOfAny(ev["v"]), titlesOfAny(ev["v"]))
		return
	}
	// patch 数组（可能带 {o:"patch",v:[…]} 包裹，也可能是裸 {v:[…]}）
	if arr, ok := ev["v"].([]any); ok {
		for _, it := range arr {
			if im, ok := it.(map[string]any); ok {
				walkThoughts(im, fn)
			}
		}
	}
}

// titlesOfAny 取 thoughts 数组里各段的 summary（短标题）。
func titlesOfAny(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, it := range arr {
		if im, ok := it.(map[string]any); ok {
			if s := str(im["summary"]); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// thoughtsOfAny 把 thoughts 数组拼成正文串（只取 content，summary 是短标题）。
func thoughtsOfAny(v any) string {
	arr, ok := v.([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, it := range arr {
		im, ok := it.(map[string]any)
		if !ok {
			continue
		}
		s := str(im["content"])
		if s == "" {
			continue // 收尾帧只有 summary 没有 content，不算正文
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(s)
	}
	return b.String()
}

// reasoningRecap 取 content_type:"reasoning_recap" 的耗时摘要（如 "Worked for 49s"）。
func reasoningRecap(ev map[string]any) string {
	for _, cand := range []any{ev, ev["v"]} {
		cm, ok := cand.(map[string]any)
		if !ok {
			continue
		}
		m, ok := cm["message"].(map[string]any)
		if !ok {
			continue
		}
		c, ok := m["content"].(map[string]any)
		if !ok {
			continue
		}
		if ct, _ := c["content_type"].(string); ct == "reasoning_recap" {
			return str(c["content"])
		}
	}
	return ""
}

// ImageRef 是一张上游生成的图（CLI 侧再换真 URL）。
type ImageRef struct {
	Pointer     string `json:"asset_pointer"` // sediment://file_…
	MimeType    string `json:"mime_type,omitempty"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	GenSize     string `json:"gen_size,omitempty"`
	GenID       string `json:"gen_id,omitempty"`
	Orientation string `json:"orientation,omitempty"`
	// FileID 是 asset_pointer 去掉协议头（下载接口要它）
	FileID string `json:"file_id,omitempty"`
}

// ApplyPatch 按 JSON Patch 语义处理一帧，返回更新后的正文。
//
// 支持的指针：/message/content/parts/0（append|replace）、
// /message/status、/message/end_turn（状态收尾，不影响正文）。
func ApplyPatch(ev map[string]any, text string) string {
	if ev == nil {
		return text
	}
	// 完整 message（顶层或 v 下）——完整对象是替换语义
	for _, cand := range []any{ev, ev["v"]} {
		cm, ok := cand.(map[string]any)
		if !ok {
			continue
		}
		if m, ok := cm["message"].(map[string]any); ok && VisibleAssistant(m) {
			if t := PartsText(m); t != "" {
				return t
			}
		}
	}
	if p, _ := ev["p"].(string); p == "/message/content/parts/0" {
		switch ev["o"] {
		case "append":
			return text + str(ev["v"])
		case "replace":
			return str(ev["v"])
		}
		return text
	}
	// patch 数组：可能是 {o:"patch", v:[…]}，也可能是裸 {v:[…]}
	if arr, ok := ev["v"].([]any); ok {
		for _, it := range arr {
			if im, ok := it.(map[string]any); ok {
				text = ApplyPatch(im, text)
			}
		}
	}
	return text
}

// Turn 是一轮对话的解析结果。
type Turn struct {
	ConversationID string
	AssistantID    string // 下一轮的 parent_message_id
	Text           string
	// Reasoning 是思考正文（content_type:"thoughts" 的 thoughts[].content 累加）。
	// 上游给的是**分段**的，每段有 summary（短标题）与 content（正文）。
	Reasoning string
	// ReasoningTitles 是各段思考的小标题（summary 字段）。
	ReasoningTitles []string
	// ReasoningRecap 是上游的耗时摘要（如 "Worked for 49s"），不是思考正文。
	ReasoningRecap string
	// TurnUseCase 来自 server_ste_metadata：thinking / instant / instant search。
	// 它比请求参数可靠——是上游确认「本轮真的走了思考」的唯一客观证据。
	TurnUseCase string
	// CotVersion 是思考链版本（如 "v5"），上游升级时会变。
	CotVersion   string
	Images       []ImageRef
	Frames       int
	FinishReason string
	// ModelSlug 来自 server_ste_metadata（上游实际路由到的模型）
	ModelSlug string
	PlanType  string
	ToolName  string
	ToolUsed  bool
	Search    bool
	// Limits 是 limits_progress（额度余量；chatgpt 无 token 用量）
	Limits []LimitItem
	// FirstTokenMs 首字耗时（从请求发出到首个 text 增量）
	FirstTokenMs int64
	// Title 上游自动生成的标题
	Title string
	// Done 是否收到 [DONE]
	Done bool
}

// LimitItem 是 limits_progress 的一项。
type LimitItem struct {
	FeatureName string `json:"feature_name"`
	Remaining   int    `json:"remaining"`
	ResetAfter  string `json:"reset_after,omitempty"`
}

// ParseTurn 把整段 SSE 载荷（已去掉 data: 前缀）解析成 Turn。
//
// 单帧解析失败不算错误（首帧是裸字符串 "v1"，尾帧是 [DONE]）。
func ParseTurn(payloads []string) *Turn {
	t := &Turn{Frames: len(payloads)}
	for _, p := range payloads {
		if p == "[DONE]" {
			t.Done = true
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(p), &ev) != nil {
			continue
		}
		if id, ok := ev["conversation_id"].(string); ok && id != "" && t.ConversationID == "" {
			t.ConversationID = id
		}
		// assistant 消息 id（下一轮 parent）
		for _, cand := range []any{ev, ev["v"]} {
			cm, ok := cand.(map[string]any)
			if !ok {
				continue
			}
			if m, ok := cm["message"].(map[string]any); ok {
				if VisibleAssistant(m) {
					if id, ok := m["id"].(string); ok && id != "" {
						t.AssistantID = id
					}
					if rc, _ := m["recipient"].(string); rc == "web.run" {
						t.Search = true
					}
				}
				// 图片在 role:"tool" 消息里
				if a, ok := m["author"].(map[string]any); ok && a["role"] == "tool" {
					for _, r := range ImagesOf(m) {
						r.FileID = strings.TrimPrefix(r.Pointer, "sediment://")
						r.FileID = strings.TrimPrefix(r.FileID, "file-service://")
						t.Images = append(t.Images, r)
					}
				}
			}
		}
		t.Text = ApplyPatch(ev, t.Text)

		// 上游的「带类型」帧：类型在 ev["type"]，载荷在同级或 .metadata 下。
		// 别去找 ev["server_ste_metadata"] 这种键——那是**值**不是键，找不到只会静默拿空。
		typ, _ := ev["type"].(string)
		payload := ev
		if inner, ok := ev["metadata"].(map[string]any); ok && typ != "" {
			payload = inner
		}
		switch typ {
		case "server_ste_metadata":
			// 真实路由只有这里能证实：清单里的 gpt-5-6 会被静默折叠成 gpt-6
			t.ModelSlug = str(payload["model_slug"])
			t.PlanType = str(payload["plan_type"])
			t.ToolName = str(payload["tool_name"])
			// 思考开关的**唯一客观证据**：开启后 turn_use_case 从 instant/instant search 变 thinking，
			// 且 model_slug 变 gpt-6-t-mini（不改 model 字段，model 始终是 auto）。
			t.TurnUseCase = str(payload["turn_use_case"])
			if v := str(payload["cot_version"]); v != "" {
				t.CotVersion = v
			}
			if b, ok := payload["tool_invoked"].(bool); ok {
				t.ToolUsed = b
			}
		case "conversation_detail_metadata":
			// 额度：chatgpt 没有 token 用量，只有 limits_progress 计数
			for _, it := range anySlice(payload["limits_progress"]) {
				if im, ok := it.(map[string]any); ok {
					t.Limits = append(t.Limits, LimitItem{
						FeatureName: str(im["feature_name"]),
						Remaining:   int(i64(im["remaining"])),
						ResetAfter:  str(im["reset_after"]),
					})
				}
			}
		case "title_generation":
			if title := str(payload["title"]); title != "" {
				t.Title = title
			}
		}
		// 兼容「键即类型」的老形状（部分匿名帧曾这样）
		for _, key := range []string{"server_ste_metadata", "conversation_detail_metadata"} {
			md, ok := ev[key].(map[string]any)
			if !ok {
				continue
			}
			if inner, ok := md["metadata"].(map[string]any); ok {
				md = inner
			}
			if key == "server_ste_metadata" {
				if v := str(md["model_slug"]); v != "" {
					t.ModelSlug = v
				}
				if v := str(md["plan_type"]); v != "" {
					t.PlanType = v
				}
			}
		}
		// 推理正文（channel=analysis 的 assistant 消息）
		// 注意：这是**旧的错误假设**，chatgpt 网页实测 0 命中，保留仅作兼容；
		// 真正的思考正文在 content_type:"thoughts" 的 thoughts[] 里（见下面的 ApplyReasoning）。
		if m, ok := ev["message"].(map[string]any); ok {
			if a, ok := m["author"].(map[string]any); ok && a["role"] == "assistant" {
				if ch, _ := m["channel"].(string); ch == "analysis" {
					if s := PartsText(m); s != "" {
						t.Reasoning += s
					}
				}
			}
		}

		// 思考正文：上游走 content_type:"thoughts"（2026-10 抓包实证），
		// 与 reasoning_recap 的「Worked for 49s」分开算（后者只是耗时摘要，不是思考内容）。
		t.Reasoning = ApplyReasoning(ev, t.Reasoning)
		t.ReasoningTitles = ApplyTitles(ev, t.ReasoningTitles)
		if recap := reasoningRecap(ev); recap != "" {
			t.ReasoningRecap = recap
		}
	}
	if !t.Done && t.Frames > 0 {
		// 没收到 [DONE] 不能当成功收尾（R36：截断不得伪装完成）
		t.FinishReason = "incomplete"
	} else if t.FinishReason == "" {
		t.FinishReason = "stop"
	}
	return t
}

// 小工具（避免到处写类型断言）。

func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func i64(v any) int64 {
	if f, ok := v.(float64); ok {
		return int64(f)
	}
	return 0
}

// anySlice 把 JSON 数组转成 []any（不是数组时返回 nil，不 panic）。
func anySlice(v any) []any {
	if a, ok := v.([]any); ok {
		return a
	}
	return nil
}

// Trunc 截断长字符串（日志用）。
func Trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// StripCitations 剥掉上游内部的 <Cite refs={[...]}/> 标记。
//
// 它是 chatgpt 网页的引用格式，OpenAI 兼容协议没有这个字段，
// 留在正文里会污染下游（实测搜索回答必带）。
func StripCitations(s string) string {
	for {
		i := strings.Index(s, "<Cite refs=")
		if i < 0 {
			return s
		}
		j := strings.Index(s[i:], "/>")
		if j < 0 {
			return s
		}
		s = s[:i] + s[i+j+2:]
	}
}

// StripSearchPrefix 剥掉搜索触发前缀 "@Web search "（11 字符）。
func StripSearchPrefix(s string) string {
	return strings.TrimPrefix(s, "@Web search ")
}

// fmtAny 便于日志打印（不引 fmt 到其他文件）。
func fmtAny(v any) string { return fmt.Sprint(v) }

// containsStr 判字符串切片是否含 s。
func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
