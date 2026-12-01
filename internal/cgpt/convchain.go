package cgpt

// convchain.go —— 多轮续接的**前缀指纹链**（W3-74，移植自 dev/internal/chatgpt 的前缀链方案）。
//
// 要解决的问题：上游自己维护会话历史，本 CLI 每轮只发**最后一条 user 文本**。于是
// 「这一轮接不接上一轮」必须由我们自己认出来。而调用方（ww3 core）是**无状态**的：
// 它每次把完整 messages 重放过来，但**不保证**带 conversation_id（core 的
// chat.GenerateRequest.ConversationID 在普通 OpenAI 兼容请求里恒空）。
//
// 所以：
//   - 键 = 账号 + 「除最后一条之外的全部消息（含上一轮 assistant 回复正文）」的指纹
//     ——**不用**首句（两个对话首句相同会撞键串话），**不用**客户端会话 id（它没有）；
//   - 命中 ⇒ 带上上一轮的续接点（conversation_id + parent_message_id）；
//   - 未命中（首轮 / 客户端裁掉历史 / 换了账号）⇒ **安静新建会话**，绝不回 4xx。
//
// 为什么键里要含「上一轮回复正文」：客户端下一轮重放的历史是
// `[…, 上一轮 user, 我们下发的 assistant 正文, 新 user]`。只有把回复正文算进键，
// 「首句相同的两个不同对话」才会因为回复不同而落到不同条目上（不串话）。
//
// 落盘是**独立文件**（`<data>/convchain.json`）：绝不能塞进账号池/统计文件，
// 那些是整文件覆写，一次刷新就把链抹掉（dev R143 的同款教训）。
//
// 实测依据（W3-74 修复前）：把「记住 42 / 好我记住了 / 我刚才让你记的数字是多少」
// 三段历史完整下发，上游仍答「无法确定」——因为每轮都新建了会话。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// convChainFileName 是前缀链的状态文件名（插件数据根下）。
	convChainFileName = "convchain.json"
	// convChainMaxEntries 是条目上限：超出淘汰最久未命中者（LRU）。
	convChainMaxEntries = 512
	// convChainVersion 是落盘格式版本（只增字段，便于将来兼容读）。
	convChainVersion = 1
)

// historyMsg 是请求消息的**规范化**形态（角色小写 + 纯文本）。
//
// 指纹必须走规范化文本而不是原始 JSON 字节：客户端下一轮可能把同一条消息写成
// `content:"…"` 或 `content:[{type:"text",text:"…"}]`，字节不等则永远不命中。
type historyMsg struct {
	Role string
	Text string
}

// convEntry 是一条前缀链记录：键（前缀指纹）→ 上游续接点。
type convEntry struct {
	Key      string `json:"key"`
	ConvID   string `json:"conv_id"`
	ParentID string `json:"parent_id"`
	Created  int64  `json:"created"`
	LastHit  int64  `json:"last_hit"`
}

// convChainFile 是落盘形态（带版本号）。
type convChainFile struct {
	Version int          `json:"version"`
	Entries []*convEntry `json:"entries"`
}

// ConvChain 是前缀链的内存态 + 落盘态。
//
// Path 为空 ⇒ 纯内存（未配置数据目录），语义不变、只是重启会丢。
type ConvChain struct {
	mu      sync.Mutex
	path    string
	max     int
	loaded  bool
	dirty   bool
	entries map[string]*convEntry
}

// OpenConvChain 打开（或创建）插件数据根下的前缀链。dataDir 为空 ⇒ 纯内存模式。
//
// 加载是**惰性**的：第一次 Lookup/Put 才读盘，避免启动时多一次 I/O。
func OpenConvChain(dataDir string) *ConvChain {
	p := ""
	if dataDir != "" {
		p = filepath.Join(dataDir, convChainFileName)
	}
	return &ConvChain{path: p, max: convChainMaxEntries, entries: map[string]*convEntry{}}
}

// Lookup 查前缀指纹（命中会刷新 LastHit，用于 LRU）。
func (cc *ConvChain) Lookup(key string) (convEntry, bool) { return cc.lookupAt(key, time.Now().Unix()) }

func (cc *ConvChain) lookupAt(key string, now int64) (convEntry, bool) {
	if key == "" {
		return convEntry{}, false
	}
	cc.mu.Lock()
	defer cc.mu.Unlock()
	cc.loadLocked()
	e := cc.entries[key]
	if e == nil {
		return convEntry{}, false
	}
	if now > e.LastHit {
		e.LastHit = now
		cc.dirty = true
	}
	return *e, true
}

// Put 记一条前缀链（同键覆盖；超上限淘汰最久未命中者）。
//
// 上游没给齐续接点（convID 或 parentID 空）时**什么都不记**：宁可下一轮新建，
// 也不写一条半边记录去误导后续的父消息推断。
func (cc *ConvChain) Put(key, convID, parentID string) {
	cc.putAt(key, convID, parentID, time.Now().Unix())
}

func (cc *ConvChain) putAt(key, convID, parentID string, now int64) {
	key, convID, parentID = strings.TrimSpace(key), strings.TrimSpace(convID), strings.TrimSpace(parentID)
	if key == "" || convID == "" || parentID == "" {
		return
	}
	cc.mu.Lock()
	defer cc.mu.Unlock()
	cc.loadLocked()
	if e := cc.entries[key]; e != nil {
		e.ConvID, e.ParentID, e.LastHit = convID, parentID, now
	} else {
		cc.entries[key] = &convEntry{Key: key, ConvID: convID, ParentID: parentID, Created: now, LastHit: now}
	}
	cc.evictLocked()
	cc.dirty = true
	cc.saveLocked()
}

// evictLocked 把条目数压到上限内（淘汰 LastHit 最小者；同时刻按 Created、再按键，保证确定）。
func (cc *ConvChain) evictLocked() {
	for len(cc.entries) > cc.max {
		var victim *convEntry
		for _, e := range cc.entries {
			if victim == nil || e.LastHit < victim.LastHit ||
				(e.LastHit == victim.LastHit && (e.Created < victim.Created ||
					(e.Created == victim.Created && e.Key < victim.Key))) {
				victim = e
			}
		}
		if victim == nil {
			return
		}
		delete(cc.entries, victim.Key)
	}
}

// loadLocked 惰性读盘。文件缺失/损坏/形状不对一律**当作空链**：
// 多轮续接是锦上添花，绝不能因为一个坏文件把整条渠道打成不可用。
func (cc *ConvChain) loadLocked() {
	if cc.loaded {
		return
	}
	cc.loaded = true
	if cc.path == "" {
		return
	}
	b, err := os.ReadFile(cc.path)
	if err != nil {
		return
	}
	var f convChainFile
	if json.Unmarshal(b, &f) != nil {
		return
	}
	for _, e := range f.Entries {
		if e == nil || strings.TrimSpace(e.Key) == "" || strings.TrimSpace(e.ConvID) == "" ||
			strings.TrimSpace(e.ParentID) == "" {
			continue
		}
		cc.entries[e.Key] = e
	}
	cc.evictLocked()
}

// saveLocked 原子落盘（tmp + rename）；失败只保留脏标记（下次再试），不阻塞主流程。
func (cc *ConvChain) saveLocked() {
	if cc.path == "" {
		cc.dirty = false
		return
	}
	f := convChainFile{Version: convChainVersion}
	for _, e := range cc.entries {
		f.Entries = append(f.Entries, e)
	}
	b, err := json.Marshal(f)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(cc.path), 0o700); err != nil {
		return
	}
	tmp := cc.path + ".tmp"
	// 不是凭据，但含会话 id ⇒ 仍按 0600
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, cc.path); err != nil {
		_ = os.Remove(tmp)
		return
	}
	cc.dirty = false
}

// msgFingerprint 把「账号 + 消息序列」压成前缀键（128 bit 十六进制）。
//
// 掺账号是刻意的：conversation_id 是**账号级**凭据，A 号的会话不能给 B 号续
// （换号后命不中 ⇒ 安静新建，而不是拿别人的会话去打）。
func msgFingerprint(account string, msgs []historyMsg) string {
	h := sha256.New()
	_, _ = h.Write([]byte("chatgpt/conv/v1\x00"))
	_, _ = h.Write([]byte(account))
	for _, m := range msgs {
		_, _ = h.Write([]byte("\x00"))
		_, _ = h.Write([]byte(m.Role))
		_, _ = h.Write([]byte("\x00"))
		_, _ = h.Write([]byte(m.Text))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// FingerprintMessages 是 msgFingerprint 的导出入口（channel 层拼键用）。
func FingerprintMessages(account string, msgs []HistoryMsg) string {
	out := make([]historyMsg, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, historyMsg{Role: strings.ToLower(strings.TrimSpace(m.Role)), Text: m.Text})
	}
	return msgFingerprint(account, out)
}

// HistoryMsg 是一条规范化后的历史消息（channel 层构造后交给 FingerprintMessages）。
type HistoryMsg struct {
	Role string
	Text string
}

// ParentResolveSentinel 是前缀链里「只知道会话、不知道续接消息」的占位值（W3-74）。
//
// 为什么需要它：上游流式回复常只给 conversation_id，assistant 消息 id 拿不到
// （实测 3/3 为空），于是本轮无法直接得出下一轮的 parent_message_id。
// 存这个哨兵而不是放弃整条链——下一轮命中后把它换成「留空 ParentMsgID」，
// 由 Chat 内部走 resolveParent 回查会话叶子（零配额 GET，见 chat.go）。
//
// 它的字面量刻意与上游的根消息哨兵 "client-created-root" 不同：那个是**真实可发出**
// 的父消息值，混用会让「不知道」被当成「接在根上」，看起来像续上其实开的是新分支。
const ParentResolveSentinel = "\x00resolve-parent\x00"
