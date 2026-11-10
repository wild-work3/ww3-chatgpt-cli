package cgpt

// 思考链解析回归。样例帧直接抄自 2026-10-26 真实网页抓包（saz2 的 040 会话），
// 不要手改成"看起来对"的形状——上游的帧结构就是这几条，改了就测不出真 bug。

import (
	"encoding/json"
	"strings"
	"testing"
)

// 帧1：首帧完整 thoughts 消息（summary 短标题 + content 正文）。
const frameThoughtsFull = `{"v":{"message":{"id":"063ea9f7-5333-4bc7-99e3-076ca9dd7408","author":{"role":"assistant","name":null,"metadata":{}},"create_time":null,"update_time":null,"content":{"content_type":"thoughts","thoughts":[{"summary":"构思故事框架","content":"我会把它设计成「程序员异界求生＋鲸鱼娘系统＋克苏鲁谜团」：系统能查询世界规则，却以记忆、理智和因果为代价；主线围绕现实漏洞、深海古神与身份真相展开。","chunks":[],"finished":true}],"source_analysis_msg_id":"0262502f-6cd7-4681-a441-3e51507d93dd"},"status":"finished_successfully","end_turn":false,"weight":1.0,"metadata":{"reasoning_status":"is_reasoning","resolved_model_slug":"gpt-6-t-mini","cot_version":"v5","summary_type":"raw_cot"},"recipient":"all","channel":"final"}},"conversation_id":"6ae0416e-ae80-83ec-a376-bfee25cc1977"}`

// 帧2：增量 patch（/message/content/thoughts append）。
const frameThoughtsAppend = `{"p":"","o":"patch","v":[{"p":"/message/content/thoughts","o":"append","v":[{"summary":"完善设定冲突","content":"我会让魔法成为现实语法，施法错误会生成恐怖异常；鲸鱼娘既是可爱向导，也是缺失日志的检索碎片。","chunks":[],"finished":true}]},{"p":"/message/metadata/reasoning_group_id","o":"add","v":"fce649d3-7bb7-47fa-b015-54e1ee73f2dd"}],"c":10}`

// 帧3：收尾帧——只有 summary（合并标题），content 是空串，**不计入正文**。
const frameThoughtsSummaryOnly = `{"p":"/message/content/thoughts","o":"append","v":[{"summary":"构思故事框架并完善设定冲突","content":"","chunks":[],"finished":true}],"c":10}`

// 帧4：reasoning_recap（耗时摘要，不是思考正文）。
const frameRecap = `{"p":"","o":"add","v":{"message":{"id":"092a905a-7a14-4a37-a555-a84ed5091b6e","author":{"role":"assistant","metadata":{}},"content":{"content_type":"reasoning_recap","content":"Worked for 49s"},"status":"finished_successfully","end_turn":false,"weight":1.0,"metadata":{"reasoning_status":"reasoning_ended","finished_duration_sec":49,"cot_version":"v5"},"recipient":"all","channel":"final"}},"conversation_id":"6ae0416e-ae80-83ec-a376-bfee25cc1977","c":14}`

// 帧5：server_ste_metadata（thinking 的客观证据）。
const frameSteThinking = `{"type":"server_ste_metadata","metadata":{"model_slug":"gpt-6-t-mini","resolved_model_slug":"gpt-6-t-mini","turn_use_case":"thinking","did_auto_switch_to_reasoning":false,"cot_version":"v5","reasoning_status":"is_reasoning","plan_type":"free","server_ttfvt_ms":7817.02}}`

// 帧6：非思考轮的 server_ste_metadata 对照。
const frameSteInstant = `{"type":"server_ste_metadata","metadata":{"model_slug":"gpt-6","turn_use_case":"instant search","did_auto_switch_to_reasoning":false,"cot_version":"","plan_type":"free","server_ttfvt_ms":3607.63}}`

func TestParseTurnThoughts(t *testing.T) {
	turn := ParseTurn([]string{"\"v1\"", frameThoughtsFull, frameThoughtsAppend,
		frameThoughtsSummaryOnly, frameRecap, frameSteThinking, "[DONE]"})

	wantReason := "我会把它设计成「程序员异界求生＋鲸鱼娘系统＋克苏鲁谜团」：系统能查询世界规则，却以记忆、理智和因果为代价；主线围绕现实漏洞、深海古神与身份真相展开。" +
		"\n我会让魔法成为现实语法，施法错误会生成恐怖异常；鲸鱼娘既是可爱向导，也是缺失日志的检索碎片。"
	if turn.Reasoning != wantReason {
		t.Fatalf("思考正文不符\n得到: %q\n期望: %q", turn.Reasoning, wantReason)
	}
	// 收尾帧的 summary 不得混进正文
	if strings.Contains(turn.Reasoning, "构思故事框架并完善设定冲突") {
		t.Fatal("收尾帧的 summary 被误当成思考正文")
	}
	if turn.ReasoningRecap != "Worked for 49s" {
		t.Fatalf("reasoning_recap 不符: %q", turn.ReasoningRecap)
	}
	if got := strings.Join(turn.ReasoningTitles, "|"); got != "构思故事框架|完善设定冲突|构思故事框架并完善设定冲突" {
		t.Fatalf("思考小标题不符: %q", got)
	}
	if turn.TurnUseCase != "thinking" {
		t.Fatalf("turn_use_case 不符: %q", turn.TurnUseCase)
	}
	if turn.CotVersion != "v5" {
		t.Fatalf("cot_version 不符: %q", turn.CotVersion)
	}
	if turn.ModelSlug != "gpt-6-t-mini" {
		t.Fatalf("model_slug 不符: %q", turn.ModelSlug)
	}
	if !turn.Done {
		t.Fatal("未识别 [DONE]")
	}
}

// 非思考轮不得产出任何思考正文（防止把正文误判成思考）。
func TestParseTurnNoThoughts(t *testing.T) {
	turn := ParseTurn([]string{"\"v1\"", frameSteInstant, "[DONE]"})
	if turn.Reasoning != "" || turn.ReasoningRecap != "" || len(turn.ReasoningTitles) != 0 {
		t.Fatalf("非思考轮产出了思考内容: reason=%q recap=%q titles=%v",
			turn.Reasoning, turn.ReasoningRecap, turn.ReasoningTitles)
	}
	if turn.TurnUseCase != "instant search" {
		t.Fatalf("turn_use_case 不符: %q", turn.TurnUseCase)
	}
}

// systemHints 的组合取值（search/think 各自与共存）。
func TestSystemHints(t *testing.T) {
	cases := []struct {
		search bool
		effort string
		want   string
	}{
		{false, "", ""},
		{true, "", "search"},
		{false, EffortOn, "reason"},
		{true, EffortOn, "search,reason"},
		// auto/off 都不发 reason 提示（hint 级：off 不保证上游不思考，只是不主动要求）
		{false, "auto", ""},
		{false, "off", ""},
		{true, "off", "search"},
	}
	for _, c := range cases {
		got := strings.Join((&ChatRequest{Search: c.search, Effort: c.effort}).systemHints(), ",")
		if got != c.want {
			t.Fatalf("search=%v effort=%q 得到 %q 期望 %q", c.search, c.effort, got, c.want)
		}
	}
}

// conversationBody 里 system_hints 必须同时写进顶层与 messages[0].metadata（抓包实证两处同值）。
func TestConversationBodyReasonHints(t *testing.T) {
	tr := &Transport{}
	req := &ChatRequest{Prompt: "hi", Model: "auto", Effort: EffortOn,
		Timezone: "Asia/Shanghai", TimezoneOffsetM: -480}
	body := tr.conversationBody(req, "hi")
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if got := toStrSlice(m["system_hints"]); got != "reason" {
		t.Fatalf("顶层 system_hints 不符: %q", got)
	}
	msgs, _ := m["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages 长度不符: %d", len(msgs))
	}
	md, _ := msgs[0].(map[string]any)["metadata"].(map[string]any)
	if got := toStrSlice(md["system_hints"]); got != "reason" {
		t.Fatalf("messages[0].metadata.system_hints 不符: %q", got)
	}
	// 思考不该带 serialization_metadata（那是 search 的 @Web search 前缀偏移）
	if _, ok := md["serialization_metadata"]; ok {
		t.Fatal("思考轮不该带 serialization_metadata")
	}
}

// toStrSlice 把 []any/[]string 拼成逗号串（测试辅助）。
func toStrSlice(v any) string {
	switch a := v.(type) {
	case []string:
		return strings.Join(a, ",")
	case []any:
		var out []string
		for _, x := range a {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return strings.Join(out, ",")
	}
	return ""
}
