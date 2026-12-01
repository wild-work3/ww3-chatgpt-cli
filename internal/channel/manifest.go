package channel

// manifest 与方法表组装（PLUGIN_CLI §2 / PLUGIN_PROTOCOL §3）。

import (
	"context"
	"encoding/json"

	pcli "github.com/pyichiban/chatgpt-cli/internal/protocol/cli"
	"github.com/pyichiban/chatgpt-cli/internal/protocol/jsonl"
	"github.com/pyichiban/chatgpt-cli/internal/protocol/meta"
	"github.com/pyichiban/chatgpt-cli/internal/protocol/plugin"
)

const (
	// ID 是插件 ID，同时是模型命名空间前缀。
	ID = "chatgpt"
	// Name 是展示名。
	Name = "ChatGPT"
	// Version 与 glm2cli 同版本号起点。
	Version = "2.0.0"
	// ModelPrefix 是模型命名空间前缀。
	ModelPrefix = ID + "/"

	// RegionAnon 是匿名通道的渠道实例 ID / 模型前缀（W3-75）。
	//
	// 匿名与登录拆成两个渠道实例后，模型名前缀各不同（`chatgpt/` 与 `chatgpt-anon/`），
	// core 的路由第 ④ 级按前缀反查渠道，因此两者互不干扰。
	RegionAnon = "chatgpt-anon"
)

// Manifest 返回 ww3 渠道插件清单。
//
// 与 glm 的差异（都因上游能力不同）：
//   - 不声明 `systemone.decide`（chatgpt 无结构化决策接口）；
//   - 声明 `images.generate`（实测 free 号也能生图，N 张参考图走原生多图上传，
//     不需要拼版也不需要图床——这是与 glm 最大的实现差异）；
//   - 不声明 `accounts.checkin`（chatgpt 无签到）；
//   - 声明 `accounts.resource_detail`（额度来自 limits_progress，比 glm 的积分更细）。
func Manifest() meta.Manifest {
	return meta.Manifest{
		ID: ID, Name: Name, Version: Version,
		// 两个渠道实例分开（W3-75）：匿名通道与登录通道是**两个能力面**，不是同一个渠道的两种状态。
		//
		// 理由：上游匿名端点（/backend-anon/）与登录端点（/backend-api/）不是同一份配额、
		// 也不能共享会话——匿名无会话概念、无生图、24K 上限。混在一个渠道里导致：
		//   ① 模型清单只能二选一，用户看不清「哪些模型要登录」；
		//   ② 渠道没凭据时静默降级为匿名，用户以为在用自己的账号（用量/额度记不清）；
		//   ③ 匿名用户必须先「登录」一次才能用（可它根本不需要凭据）。
		// 拆开后：装了插件即有 chatgpt-anon 可直接对话（零操作），想用真账号再往 chatgpt 登录。
		DefaultChannels: []meta.DefaultChannel{
			{ID: ID, Name: Name, Config: map[string]any{}},
			{ID: RegionAnon, Name: "ChatGPT 匿名", Config: map[string]any{"region": RegionAnon}},
		},
		Protocol:        meta.ProtocolRng{Min: 1, Max: 1},
		Execution:       meta.Execution{Control: "call", Conversation: "call", MaxWorkers: 4},
		Icon:            "chatgpt", Color: "#10a37f",
		Description: "ChatGPT chatgpt.com 逆向渠道（Codex webview 指纹；支持对话/联网搜索/生图/参考图改图 与 会话管理）",
		// dashboard 插槽：ui.main 声明只读会话管理面板（列表/历史/Markdown 导出），
		// 由 gateway 挂 /ext/chatgpt/ 并在主面板生成「会话管理」标签（W3-61）。
		UI: &meta.UI{Main: []meta.Slot{{ID: "conv", Title: "会话管理", Entry: "index.html"}}},
		Capabilities: meta.Capabilities{
			Control: []string{
				"models.list", "config.schema",
				"accounts.list", "accounts.remove", "accounts.resource_detail", "accounts.refresh",
				"auth.methods", "auth.begin", "auth.status", "auth.finish", "auth.cancel",
				"images.generate", "stats.get", "health.check", "ping",
			},
			Conversation: []string{"chat.generate"},
		},
	}
}

// Registry 组装全部方法（Lifecycle 钦定的 initialize/capabilities.list/ping/health.check/shutdown）。
func (ch *Channel) Registry() *plugin.Registry {
	reg := plugin.New()
	reg.Lifecycle(Manifest())
	// W3-59：请求/响应落盘（WW3_TRACE=1 时生效）。
	reg.SetTrace(pcli.Trace(ch.Data, ID))

	// ── 会话面 ──
	reg.HandleStream("chat.generate", ch.ChatGenerate)

	// ── 控制面 ──
	reg.Handle("images.generate", ch.ImagesGenerate) // 无事件帧，只写一帧 result（W3-20）
	reg.Handle("models.list", ch.ModelsList)
	reg.Handle("config.schema", ch.ConfigSchema)
	reg.Handle("accounts.list", ch.AccountsList)
	reg.Handle("accounts.remove", ch.AccountsRemove)
	reg.Handle("accounts.resource_detail", ch.AccountsResourceDetail)
	reg.Handle("accounts.refresh", ch.AccountsRefresh)
	reg.Handle("auth.methods", ch.AuthMethods)
	reg.Handle("auth.begin", ch.AuthBegin)
	reg.Handle("auth.status", ch.AuthStatus)
	reg.Handle("auth.finish", ch.AuthFinish)
	reg.Handle("auth.cancel", ch.AuthCancel)
	reg.Handle("stats.get", ch.StatsGet)
	// systemone.decide：契约钦定「命令仍须存在」——注册兜底句柄回 not_supported
	// （manifest 未声明，core 不会把本插件选进 systemone）。
	reg.Handle("systemone.decide", func(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
		return nil, errf("not_supported", "channel", "chatgpt 渠道不支持 systemone.decide（上游无结构化决策接口）")
	})
	return reg
}

// errf 构造 ErrObj 短助手。
func errf(kind, scope, format string, a ...any) *jsonl.ErrObj {
	return jsonl.Errorf(kind, scope, format, a...)
}

// mustJSON 序列化（失败返回 null 对象，不 panic）。
func mustJSON(v any) jsonl.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return jsonl.RawMessage(`{}`)
	}
	return b
}

func boolPtr(b bool) *bool { return &b }
