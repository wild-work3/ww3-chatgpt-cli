package cgpt

import "testing"

// 造一条可见 assistant 消息（VisibleAssistant 的四道判据都要过）。
func mkAssistant(id string) map[string]any {
	return map[string]any{
		"id":        id,
		"author":    map[string]any{"role": "assistant"},
		"recipient": "all",
		"channel":   "final",
		"content":   map[string]any{"content_type": "text", "parts": []any{"x"}},
	}
}

// 造一条 user 消息。
func mkUser(id string) map[string]any {
	return map[string]any{
		"id":        id,
		"author":    map[string]any{"role": "user"},
		"recipient": "all",
		"content":   map[string]any{"content_type": "text", "parts": []any{"q"}},
	}
}

// 造一个 mapping 节点。
func mkNode(id, parent string, kids ...string) map[string]any {
	cs := make([]any, 0, len(kids))
	for _, k := range kids {
		cs = append(cs, k)
	}
	return map[string]any{"id": id, "parent": parent, "children": cs}
}

func TestConvTipPrefersCurrentNode(t *testing.T) {
	d := &ConvDetail{
		CurrentNode: "leaf",
		Messages:    []map[string]any{mkUser("u1"), mkAssistant("a1"), mkAssistant("a2")},
	}
	// current_node 最可信：即便 messages 里最后一条是 a2，也以 leaf 为准
	if got := ConvTip(d); got != "leaf" {
		t.Fatalf("应取 current_node，得到 %q", got)
	}
}

func TestConvTipWalksMappingChildren(t *testing.T) {
	// current_node 为空时，从 client-created-root 沿 children 走到叶子
	d := &ConvDetail{
		Mapping: map[string]any{
			"client-created-root": mkNode("client-created-root", "", "u1"),
			"u1":                  mkNode("u1", "client-created-root", "a1"),
			"a1":                  mkNode("a1", "u1", "u2"),
			"u2":                  mkNode("u2", "a1", "a2"),
			"a2":                  mkNode("a2", "u2"),
		},
	}
	if got := ConvTip(d); got != "a2" {
		t.Fatalf("应走到叶子 a2，得到 %q", got)
	}
}

func TestConvTipFallsBackToLastAssistant(t *testing.T) {
	// 无 current_node、无 mapping → 取最后一条可见 assistant
	d := &ConvDetail{Messages: []map[string]any{mkUser("u1"), mkAssistant("a1"), mkUser("u2"), mkAssistant("a2")}}
	if got := ConvTip(d); got != "a2" {
		t.Fatalf("应取最后一条 assistant a2，得到 %q", got)
	}
}

func TestConvTipSkipsHiddenAndNonFinal(t *testing.T) {
	// 隐藏消息与非 final 通道都不算叶子
	hidden := mkAssistant("h1")
	hidden["metadata"] = map[string]any{"is_visually_hidden_from_conversation": true}
	notFinal := mkAssistant("n1")
	notFinal["channel"] = "commentary"
	d := &ConvDetail{Messages: []map[string]any{mkUser("u1"), mkAssistant("a1"), hidden, notFinal}}
	if got := ConvTip(d); got != "a1" {
		t.Fatalf("应跳过隐藏/非 final，得到 a1，实际 %q", got)
	}
}

func TestConvTipEmpty(t *testing.T) {
	for _, d := range []*ConvDetail{nil, {}, {Messages: nil}} {
		if got := ConvTip(d); got != "" {
			t.Fatalf("空会话应返回空串，得到 %q", got)
		}
	}
}

func TestConvTipIgnoresRootSentinel(t *testing.T) {
	// current_node 是哨兵值时不能当 parent 返回
	d := &ConvDetail{CurrentNode: "client-created-root", Messages: []map[string]any{mkUser("u1"), mkAssistant("a1")}}
	if got := ConvTip(d); got != "a1" {
		t.Fatalf("哨兵值应跳过，得到 %q", got)
	}
}

func TestParentOfDefault(t *testing.T) {
	if got := parentOf(&ChatRequest{}); got != "client-created-root" {
		t.Fatalf("缺省应为 client-created-root，得到 %q", got)
	}
	if got := parentOf(&ChatRequest{ParentMsgID: "abc"}); got != "abc" {
		t.Fatalf("显式值应原样返回，得到 %q", got)
	}
}
