package cgpt

// convchain_test.go —— 前缀指纹链（W3-74）。

import (
	"os"
	"path/filepath"
	"testing"
)

// TestConvChainRoundTrip 覆盖基本存取与落盘恢复。
func TestConvChainRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cc := OpenConvChain(dir)
	_ = cc
	key := FingerprintMessages("acct-1", []HistoryMsg{{"user", "记住 42"}})
	if _, ok := cc.Lookup(key); ok {
		t.Fatal("空链不该命中")
	}
	cc.Put(key, "conv-a", "msg-a")

	ent, ok := cc.Lookup(key)
	if !ok || ent.ConvID != "conv-a" || ent.ParentID != "msg-a" {
		t.Fatalf("命中内容不对: %+v ok=%v", ent, ok)
	}
	// 重开（模拟下一轮一个新进程——插件是一请求一进程，这是常态）
	cc2 := OpenConvChain(dir)
	ent2, ok := cc2.Lookup(key)
	if !ok || ent2.ConvID != "conv-a" {
		t.Fatal("前缀链没有跨进程落盘，多轮续接在真实使用中会全部失效")
	}
}

// TestConvChainPrefixDistinguishesDifferentReplies 是核心语义断言：
// 首句相同但回复不同的两个对话**不得**串到同一条链上。
//
// 键里含「上一轮回复正文」正是为了这个（只按首句做键会串话）。
func TestConvChainPrefixDistinguishesDifferentReplies(t *testing.T) {
	// 两个对话的首轮提问相同，但回复不同
	hist := []HistoryMsg{{"user", "你好"}}
	k1 := FingerprintMessages("acct", append(append([]HistoryMsg{}, hist...), HistoryMsg{"assistant", "回复A"}))
	k2 := FingerprintMessages("acct", append(append([]HistoryMsg{}, hist...), HistoryMsg{"assistant", "回复B"}))
	if k1 == k2 {
		t.Fatal("回复正文不同的两轮算出了同一个键（会串话）")
	}
}

// TestConvChainPrefixIncludesAccount 换账号必须命不中（会话 id 是账号级凭据）。
func TestConvChainPrefixIncludesAccount(t *testing.T) {
	msgs := []HistoryMsg{{"user", "同一个问题"}}
	if FingerprintMessages("acct-a", msgs) == FingerprintMessages("acct-b", msgs) {
		t.Fatal("账号没参与指纹：换号后会拿别人的会话续接")
	}
}

// TestConvChainNormalizesRoleCase 角色大小写不得影响命中
// （客户端可能写 "User" 而不是 "user"）。
func TestConvChainNormalizesRoleCase(t *testing.T) {
	if FingerprintMessages("a", []HistoryMsg{{"User", "x"}}) !=
		FingerprintMessages("a", []HistoryMsg{{"user", "x"}}) {
		t.Fatal("角色大小写影响指纹，客户端换个写法就续不上")
	}
}

// TestConvChainSkipsHalfRecords 上游没给齐续接点时什么都不记。
func TestConvChainSkipsHalfRecords(t *testing.T) {
	cc := OpenConvChain(t.TempDir())
	cc.Put("k1", "conv-x", "") // 缺 parent
	cc.Put("k2", "", "msg-x")  // 缺 conv
	cc.Put("", "c", "m")       // 缺 key
	if _, ok := cc.Lookup("k1"); ok {
		t.Fatal("缺 parent 的记录不该写入")
	}
	if _, ok := cc.Lookup("k2"); ok {
		t.Fatal("缺 conv 的记录不该写入")
	}
}

// TestConvChainEvictsLRU 验证上限与淘汰顺序。
func TestConvChainEvictsLRU(t *testing.T) {
	cc := OpenConvChain("")
	cc.max = 3
	for i, k := range []string{"a", "b", "c"} {
		cc.putAt(k, "conv-"+k, "msg-"+k, int64(100+i))
	}
	// 命中 a，让它变成最新
	_, _ = cc.lookupAt("a", 200)
	// 再加一条 ⇒ 应淘汰最久未命中的 b
	cc.putAt("d", "conv-d", "msg-d", 300)
	if _, ok := cc.Lookup("b"); ok {
		t.Fatal("LRU 未淘汰最久未命中的条目")
	}
	if _, ok := cc.Lookup("a"); !ok {
		t.Fatal("刚命中的条目被误淘汰")
	}
}

// TestConvChainToleratesCorruptFile 坏文件不得让渠道不可用（降级为空链）。
func TestConvChainToleratesCorruptFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, convChainFileName)
	if err := os.WriteFile(p, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	cc := OpenConvChain(dir)
	_ = cc
	if _, ok := cc.Lookup("anything"); ok {
		t.Fatal("坏文件应被当作空链")
	}
	// 仍可正常写入
	cc.Put("k", "c", "m")
	if _, ok := cc.Lookup("k"); !ok {
		t.Fatal("坏文件后无法写入")
	}
}

// TestConvChainMemoryMode 未配置数据目录时纯内存可用（不 panic、不报错）。
func TestConvChainMemoryMode(t *testing.T) {
	cc := OpenConvChain("")
	cc.Put("k", "c", "m")
	if ent, ok := cc.Lookup("k"); !ok || ent.ConvID != "c" {
		t.Fatal("纯内存模式不可用")
	}
}
