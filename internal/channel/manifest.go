package channel

// manifest 与方法表组装（PLUGIN_CLI §2 / PLUGIN_PROTOCOL §3）。

import (
	"context"
	"encoding/json"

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
		ID: ID, Name: Name, Version: Version, Kind: "channel",
		DefaultChannels: []meta.DefaultChannel{{ID: ID, Name: Name, Config: map[string]any{}}},
		Protocol:        meta.ProtocolRng{Min: 1, Max: 1},
		Execution:       meta.Execution{Control: "call", Conversation: "call", MaxWorkers: 4},
		Icon:            "chatgpt", Color: "#10a37f",
		Description: "ChatGPT chatgpt.com 逆向渠道（Codex webview 指纹；支持对话/联网搜索/生图/参考图改图 与 会话管理）",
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
