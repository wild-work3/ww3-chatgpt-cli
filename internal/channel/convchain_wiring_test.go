package channel

// convchain_wiring_test.go —— 前缀指纹链的**接线一致性**（W3-74）。
//
// 这里锁的是一个踩过的真 bug：写链时的键与下一轮查链时的键口径不一致，
// 于是链里明明有记录、却永远命中不了（表现为「多轮上下文全丢」）。
//
// 口径（两边必须逐字一致）：
//   查：Fingerprint(除最后一条 user 之外的全部消息)
//   写：Fingerprint(本轮全部消息 + 本轮 assistant 回复)
// 下一轮请求带的历史恰好是「上一轮全部消息 + 上一轮回复 + 新 user」，
// 故「下一轮查的」==「上一轮写的」。

import (
	"testing"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
)

// TestConvChainKeyRoundTripAcrossTurns 模拟两轮真实请求形状，断言第 2 轮能命中第 1 轮写的键。
func TestConvChainKeyRoundTripAcrossTurns(t *testing.T) {
	acct := "chatgpt-test"

	// —— 第 1 轮请求：只有一条 user ——
	turn1 := []cgpt.HistoryMsg{{Role: "user", Text: "请记住数字 7391"}}
	// 第 1 轮写链：本轮全部消息 + 本轮回复
	written := append(append([]cgpt.HistoryMsg{}, turn1...), cgpt.HistoryMsg{Role: "assistant", Text: "好的"})
	key1 := cgpt.FingerprintMessages(acct, written)
	chain := cgpt.OpenConvChain(t.TempDir())
	chain.Put(key1, "conv-1", cgpt.ParentResolveSentinel)

	// —— 第 2 轮请求：客户端重放 [user, assistant, 新 user] ——
	turn2 := []cgpt.HistoryMsg{
		{Role: "user", Text: "请记住数字 7391"},
		{Role: "assistant", Text: "好的"},
		{Role: "user", Text: "数字是多少？"},
	}
	// 第 2 轮查链：除最后一条 user 外的全部
	lookup := turn2[:len(turn2)-1]
	key2 := cgpt.FingerprintMessages(acct, lookup)

	if key1 != key2 {
		t.Fatalf("写链键与下一轮查链键不一致（多轮上下文会全丢）:\n  写=%s\n  查=%s", key1, key2)
	}
	ent, ok := chain.Lookup(key2)
	if !ok {
		t.Fatal("第 2 轮没命中第 1 轮写的链")
	}
	if ent.ConvID != "conv-1" {
		t.Fatalf("续接到错误的会话: %q", ent.ConvID)
	}
}

// TestConvChainThreeTurnsContinues 验证第 3 轮仍能沿同一条链续接。
func TestConvChainThreeTurnsContinues(t *testing.T) {
	acct := "chatgpt-test"
	chain := cgpt.OpenConvChain(t.TempDir())

	convs := []string{"c1", "c2"}
	hist := []cgpt.HistoryMsg{}
	replies := []string{"回复一", "回复二"}
	for i := 0; i < 2; i++ {
		// 本轮请求 = 已有历史 + 新 user
		req := append(append([]cgpt.HistoryMsg{}, hist...),
			cgpt.HistoryMsg{Role: "user", Text: "问题" + string(rune('A'+i))})
		// 查询时的键 = 除最后一条 user 外
		lookupKey := cgpt.FingerprintMessages(acct, req[:len(req)-1])
		if i > 0 {
			ent, ok := chain.Lookup(lookupKey)
			if !ok {
				t.Fatalf("第 %d 轮没命中之前的链", i+1)
			}
			// 第 N 轮应该续接到第 N-1 轮写的会话（convs[N-2]）
			if want := convs[i-1]; ent.ConvID != want {
				t.Fatalf("第 %d 轮续接到 %q，期望 %q", i+1, ent.ConvID, want)
			}
		}
		// 写链 = 本轮全部 + 回复
		written := append(append([]cgpt.HistoryMsg{}, req...), cgpt.HistoryMsg{Role: "assistant", Text: replies[i]})
		chain.Put(cgpt.FingerprintMessages(acct, written), convs[i], cgpt.ParentResolveSentinel)
		hist = append(req, cgpt.HistoryMsg{Role: "assistant", Text: replies[i]})
	}
}
