// Package channel 是 chatgpt-cli 的 ww3 渠道插件层：把 PLUGIN_CLI / IPC_CHAT 契约
// （chat.generate / images.generate + 控制面方法）桥接到 internal/cgpt 内核。
//
// 分层纪律：本包不做协议发明，所有行为以 ww3/docs/{PLUGIN_CLI,IPC_CHAT,PLUGIN_PROTOCOL}.md
// 为准；chatgpt 私有语义（sentinel/conduit/sediment 指针）只在 cgpt 内核里出现。
package channel

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	"github.com/wild-work3/ww3-protocol/stat"
)

// Channel 是一次插件进程会话的根对象。
type Channel struct {
	Data       string
	Auth       string // --auth 凭据标识（缺省自动选择）
	Base       string // --base-url 覆盖
	Timeout    time.Duration
	Profile    string // TLS 指纹档（chrome_152 等）
	Identity   string // codex | legacy
	Anon       bool   // 无凭据（= 未给 --auth），不是开关
	Prefetch   bool   // 对话后并行预取下一轮 token
	AllowDrift bool   // 指纹漂移时仍继续
	NoCache    bool   // 禁用磁盘缓存
	Debug      bool
	Insecure   bool
	// Region 是渠道实例的能力面（W3-75）："chatgpt"（登录通道）或
	// "chatgpt-anon"（匿名通道）。它同时决定模型前缀与凭据语义。
	Region string

	store *cgpt.Store
	stat  *stat.Store
	cfg   map[string]any // config.json + --config 合并结果

	// 登录流程表：落盘在 <data>/auths/flows/<id>.json（见 flowstore.go）。
	// 插件是一请求一进程（W3-20），auth.begin / auth.finish / auth.status 会被 core
	// 拆成不同进程，流程必须跨进程持久化，否则 finish 查不到 begin 建的 flow。
	flows *flowStore

	// convChain 是多轮续接的前缀指纹链（W3-74）：core 无状态下发完整历史，
	// 靠它把「这一轮接哪条上游会话」认出来。纯内存模式时 dataDir 为空。
	convChain *cgpt.ConvChain
}

// New 打开数据目录（懒建 auths/logs/stats 子目录）并加载 <data>/config.json。
func New(dataDir string) (*Channel, error) {
	// 缺省开预取（降首字延迟，见 cgpt/tokencache.go）
	ch := &Channel{Data: dataDir, store: cgpt.NewStore(dataDir), Prefetch: true}
	ch.flows = newFlowStore(dataDir)
	ch.convChain = cgpt.OpenConvChain(dataDir)
	for _, sub := range []string{"auths", "logs", "stats"} {
		if err := os.MkdirAll(filepath.Join(dataDir, sub), 0o700); err != nil {
			return nil, err
		}
	}
	ch.stat = stat.OpenFor(dataDir, ID) // W3-58：统计平铺在 <data>/stats/plugin@<id>@<day>.jsonl
	// config.json 缺失/损坏都容忍：插件应能在空配置下运行
	if b, err := os.ReadFile(filepath.Join(dataDir, "config.json")); err == nil {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			ch.cfg = m
		}
	}
	return ch, nil
}

// SetConfig 合并 --config（json 串或 @file）进基础配置（非空键覆盖）。
func (ch *Channel) SetConfig(configJSON string) error {
	if configJSON == "" {
		return nil
	}
	b := []byte(configJSON)
	if len(configJSON) > 1 && configJSON[0] == '@' {
		var err error
		if b, err = os.ReadFile(configJSON[1:]); err != nil {
			return cgpt.NewErr(cgpt.CUsage, "读取 --config 文件失败: %v", err)
		}
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return cgpt.NewErr(cgpt.CUsage, "--config 不是合法 JSON 对象: %v", err)
	}
	if ch.cfg == nil {
		ch.cfg = m
		return nil
	}
	for k, v := range m {
		if s, ok := v.(string); !ok || s != "" { // 空串视为未设置
			ch.cfg[k] = v
		}
	}
	return nil
}

// cfgStr 取配置字符串键。
func (ch *Channel) cfgStr(key string) string {
	if ch.cfg == nil {
		return ""
	}
	s, _ := ch.cfg[key].(string)
	return s
}

// cfgBool 取配置布尔键。
func (ch *Channel) cfgBool(key string) bool {
	if ch.cfg == nil {
		return false
	}
	b, _ := ch.cfg[key].(bool)
	return b
}

// Client 按请求构造内核客户端。
//
// 凭据优先级：account_uid > channel_config.auth > --auth > auths 第一条未过期 > 匿名。
// **匿名不是兜底错误**：chatgpt 匿名通道是真实可用的（能力矩阵不同，见 docs/对齐评估.md），
// 所以没有凭据时不报错，而是标记 Anon。
func (ch *Channel) Client(ctx context.Context, uid string, channelCfg json.RawMessage) (*cgpt.Client, error) {
	cfg := cgpt.Config{
		DataDir:    ch.Data,
		AuthName:   ch.Auth,
		BaseURL:    ch.Base,
		Profile:    ch.Profile,
		Identity:   ch.Identity,
		Anon:       ch.Anon,
		Prefetch:   ch.Prefetch,
		AllowDrift: ch.AllowDrift,
		Debug:      ch.Debug,
		Insecure:   ch.Insecure,
	}
	if ch.NoCache {
		cfg.DataDir = "" // 磁盘缓存全关（首页缓存与 token 预取都靠 DataDir）
	}
	// config.json 里的默认值
	if v := ch.cfgStr("base_url"); v != "" && cfg.BaseURL == "" {
		cfg.BaseURL = v
	}
	if v := ch.cfgStr("proxy"); v != "" {
		cfg.Proxy = v
	}
	if v := ch.cfgStr("tls_profile"); v != "" && cfg.Profile == "" {
		cfg.Profile = v
	}
	if v := ch.cfgStr("identity"); v != "" && cfg.Identity == "" {
		cfg.Identity = v
	}
	if v := ch.cfgStr("auth"); v != "" && cfg.AuthName == "" {
		cfg.AuthName = v
	}
	if n, ok := ch.cfg["timeout"].(float64); ok && n > 0 && cfg.Timeout == 0 {
		cfg.Timeout = int(n)
	}
	// channel_config 覆盖（core 下发，优先级最高）
	if len(channelCfg) > 0 {
		cgpt.MergeChannelConfig(&cfg, channelCfg)
	}
	// account_uid 最高优先
	if uid != "" {
		cfg.AuthName = uid
	}
	if ch.Timeout > 0 && cfg.Timeout == 0 {
		cfg.Timeout = int(ch.Timeout / time.Second)
	}
	if v := ch.cfgStr("insecure"); v == "true" {
		cfg.Insecure = true
	}
	// 匿名是**推导结果**，不是开关：没有任何凭据来源才算匿名（m04639 #2）。
	// config.json 里的 anon:true 仍可强制匿名（core/旧配置兼容）。
	hasCred := cfg.AuthName != "" || cfg.AccessToken != "" || len(cfg.Cookies) > 0
	if ch.cfgBool("anon") {
		cfg.Anon = true
	} else {
		cfg.Anon = !hasCred
	}
	return cgpt.Open(cfg)
}

// NormalizeRegion 把渠道实例配置里的 region 归一为两个合法值。
//
// 只认 `chatgpt-anon`（匿名）；空/未知一律当登录通道 `chatgpt`——
// 「没说要匿名」就不该悄悄走匿名（那会让用户以为在用自己账号，实测踩过）。
func NormalizeRegion(s string) string {
	if strings.TrimSpace(s) == RegionAnon {
		return RegionAnon
	}
	return ID
}

// RegionName 返回本渠道实例的能力面（缺省登录通道）。
func (ch *Channel) RegionName() string {
	if ch.Region != "" {
		return NormalizeRegion(ch.Region)
	}
	return NormalizeRegion(ch.cfgStr("region"))
}

// Anonymous 是本**实例**是否匿名：region=chatgpt-anon 恒定匿名，其余看有没有凭据。
//
// 与 Client() 里 cfg.Anon 分工：那里是「本账号有没有凭据」，这里是
// 「本渠道实例是不是匿名通道」。匿名实例不查凭据（查了会把登录凭据误用到匿名端点上）。
func (ch *Channel) Anonymous() bool { return ch.RegionName() == RegionAnon }

// Prefix 返回本实例的模型命名空间前缀（匿名实例为 `chatgpt-anon/`）。
func (ch *Channel) Prefix() string { return ch.RegionName() + "/" }

// Record 写一条流水（stat 未初始化时静默跳过）。
func (ch *Channel) Record(rec stat.Record) {
	if ch.stat == nil {
		return
	}
	rec.Channel = ID
	if rec.TS == "" {
		rec.TS = time.Now().UTC().Format(time.RFC3339)
	}
	ch.stat.Append(rec)
}

// Store 暴露凭据库（CLI accounts/login 直连用）。
func (ch *Channel) Store() *cgpt.Store { return ch.store }

// AtoiDefault 便于解析配置里的字符串数字。
func AtoiDefault(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}
