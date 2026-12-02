// Package cli 是 chatgpt-cli 的命令层：ww3 PLUGIN_CLI 契约的外壳 + chatgpt 私有便利命令。
//
// 双重身份（与 glm2cli 一致）：
//   - 独立 CLI：`chatgpt chat --prompt "你好"`，事件流走 stdout 的 JSONL；
//   - ww3 渠道插件：`chatgpt call --data <dir>`，stdin 读一帧 invoke 走 IPC。
//
// 参数风格硬约定（W3-21）：开关一律双短横线全名、无位置参数（命令名除外）；
// stdout 只出 JSONL 数据，日志/进度全走 stderr 与 <data>/logs/chatgpt.log。
//
// 与 glm2cli 的实质差异（都源于上游机制，见 docs/协议.md）：
//   - **每轮对话前要重走 sentinel 五步**（token 一次性 + conduit 60s），首字慢 3~6 秒；
//     所以 chat 会先发一条 `item{step:"sentinel"}` 进度事件，用户不会以为卡死。
//     降延迟靠 <data>/cache/：首页缓存 + **token 预取**（复刻浏览器行为，见 cgpt/tokencache.go）；
//   - **不提供 --auth 即匿名**（不再有 --anon 开关），能力矩阵不同；
//   - 图片产物是 `sediment://file_…` 指针不是 http URL，要两步换真 URL 且签名会过期；
//   - **没有 token 用量**，只有 limits_progress 额度计数（usage 事件只带耗时）。
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	"github.com/pyichiban/chatgpt-cli/internal/channel"
	pcli "github.com/wild-work3/ww3-protocol/cli"
)

// VERSION 与 go.mod 保持一致（发版时同步）。
const VERSION = "2.0.0"

// env 是一次进程生命周期的共享状态。
type env struct {
	ctx   context.Context
	out   *json.Encoder
	start time.Time
}

// common 是渠道类命令共用的开关（PLUGIN_CLI §3；call/stdio 只有 --data）。
// 全部存 flagset 指针：注册时值还没解析，存值拷贝永远是空串。
type common struct {
	data, auth, config, base, proxy, profile, identity *string
	timeout                                            *int
	prefetch, allowDrift, noCache, debug, insecure     *bool
}

func addCommon(c *pcli.Command) *common {
	return &common{
		data:       c.Str("data", "", "数据目录（缺省 $WW3_DATA → exe 所在目录）"),
		auth:       c.Str("auth", "", "凭据标识 = auths 目录下凭据文件名（去 .json）；**留空即匿名通道**，传 auto 自动挑第一条未过期"),
		config:     c.Str("config", "", "渠道配置 JSON 或 @file（覆盖 <data>/config.json）"),
		base:       c.Str("base-url", "", "上游基址覆盖（联调 mock 用）"),
		proxy:      c.Str("proxy", "", "出站代理（socks5h:// 或 http://）"),
		profile:    c.Str("tls-profile", "", "TLS 指纹档（chrome_146|chrome_150|chrome_152…）"),
		identity:   c.Str("identity", "", "身份族 codex|legacy"),
		timeout:    c.Int("timeout", 0, "非流式请求超时（秒）；流式不受限"),
		prefetch:   c.Bool("prefetch", true, "对话发出后并行预取下一轮 sentinel token（降首字延迟，缺省开）"),
		allowDrift: c.Bool("allow-drift", false, "指纹漂移时仍继续（缺省 fail-closed，见 docs/协议.md §升级预警）"),
		noCache:    c.Bool("no-cache", false, "禁用 <data>/cache/ 下所有磁盘缓存（调试用）"),
		debug:      c.Bool("debug", false, "详细日志到 stderr"),
		insecure:   c.Bool("insecure", false, "跳过 TLS 校验（仅本地抓包调试）"),
	}
}

// open 构造渠道对象（凭据/统计/登录编排都挂在它上面）。
func (e *env) open(cf *common) (*channel.Channel, error) {
	ch, err := channel.New(pcli.ResolveData(*cf.data))
	if err != nil {
		return nil, err
	}
	ch.Auth, ch.Base, ch.Profile, ch.Identity = *cf.auth, *cf.base, *cf.profile, *cf.identity
	ch.Debug, ch.Insecure = *cf.debug, *cf.insecure
	ch.Prefetch, ch.AllowDrift, ch.NoCache = *cf.prefetch, *cf.allowDrift, *cf.noCache
	// 匿名不是开关，是「没给 --auth」的后果（m04639 #2）
	ch.Anon = *cf.auth == ""
	if *cf.timeout > 0 {
		ch.Timeout = time.Duration(*cf.timeout) * time.Second
	}
	// --proxy 与 --config 合并成渠道配置（--config 优先级更高，后设）
	if *cf.proxy != "" {
		if err := ch.SetConfig(fmt.Sprintf(`{"proxy":%q}`, *cf.proxy)); err != nil {
			return nil, err
		}
	}
	if err := ch.SetConfig(*cf.config); err != nil {
		return nil, err
	}
	return ch, nil
}

// client 快捷：默认渠道配置下拿一个内核客户端（便利命令直连用；IPC 命令走 registry）。
func (e *env) client(cf *common) (*channel.Channel, *cgpt.Client, error) {
	ch, err := e.open(cf)
	if err != nil {
		return nil, nil, err
	}
	c, err := ch.Client(e.ctx, "", nil)
	return ch, c, err
}

// ── 输出原语（事件契约与 glm2cli 的 internal/glm/event.go 同构） ──

func (e *env) ev(ev *cgpt.Event) {
	ev.V = cgpt.EV
	if err := e.out.Encode(ev); err != nil {
		fmt.Fprintf(os.Stderr, "写 stdout 失败: %v\n", err)
	}
}

func (e *env) result(cmd string, data any) {
	e.ev(&cgpt.Event{Type: "result", Cmd: cmd, Data: mustJSON(data)})
}

func (e *env) passthrough(cmd string, raw json.RawMessage) {
	e.ev(&cgpt.Event{Type: "result", Cmd: cmd, Data: raw})
}

func (e *env) fail(err error) {
	e.ev((&cgpt.Event{}).Err(err))
}

// step 发一条 item 进度事件（chatgpt 专用：sentinel 预检要 3~6 秒，必须让用户看到进度）。
func (e *env) step(cmd, step string, extra map[string]any) {
	m := map[string]any{"step": step}
	for k, v := range extra {
		m[k] = v
	}
	e.ev(&cgpt.Event{Type: "item", Cmd: cmd, Data: mustJSON(m)})
}

// warn 发一条 warn 事件（不终止流程）。
func (e *env) warn(code, msg string) {
	e.ev(&cgpt.Event{Type: "warn", Code: code, Message: msg})
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // 本地构造的数据不可能序列化失败
	}
	return b
}

// code 退出码 = cgpt.Error.Code 数值（schema 里的 exit_codes）。
func code(err error) int {
	if ge, ok := err.(*cgpt.Error); ok {
		return int(ge.Code)
	}
	return int(cgpt.CUpstream)
}

// ── 小工具 ──

// readPrompt 提示词来源：--prompt 优先，"-" 强制 stdin；缺省时 stdin 非 TTY 自动读。
func readPrompt(flagVal string) (string, error) {
	if flagVal == "-" {
		return readStdin()
	}
	if flagVal != "" {
		return flagVal, nil
	}
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		return "", cgpt.NewErr(cgpt.CUsage, "没有提示词：用 --prompt 传入，或从 stdin 管道输入")
	}
	return readStdin()
}

func readStdin() (string, error) {
	b, err := io.ReadAll(io.LimitReader(os.Stdin, 8<<20))
	if err != nil {
		return "", cgpt.NewErr(cgpt.CUsage, "读 stdin 失败: %v", err)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", cgpt.NewErr(cgpt.CUsage, "stdin 是空的")
	}
	return s, nil
}

func readStdinBytes() ([]byte, error) { return io.ReadAll(io.LimitReader(os.Stdin, 8<<20)) }

func mask(tok string) string { return cgpt.Mask(tok) }

func goVersion() string { return runtime.Version() }

// handler 是单个命令的执行体，返回退出码。
type handler func(c *pcli.Command) int

// Main 是进程入口（main.go 调用），返回退出码。
func Main(argv []string) int {
	app := pcli.NewApp("chatgpt", "ChatGPT(chatgpt.com) 逆向通道 CLI / ww3 渠道插件（chatgpt）", "")
	channelManifest := channel.Manifest()
	app.SetManifestVersion(channelManifest.ID, channelManifest.Version,
		channelManifest.Protocol.Min, channelManifest.Protocol.Max) // --version 自报身份（W3-57）
	handlers := registerAll(app)
	cmd, err := app.Parse(argv)
	if err == pcli.ErrHelp {
		return 0
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "chatgpt: %v\n", err)
		return 2
	}
	h, ok := handlers[cmd.Name]
	if !ok {
		fmt.Fprintf(os.Stderr, "chatgpt: 命令 %q 未注册\n", cmd.Name)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mainCtx = ctx
	e := &env{ctx: ctx, start: time.Now()}
	e.out = json.NewEncoder(os.Stdout)
	e.out.SetEscapeHTML(false) // 正文里的 < > & 不能被转义，否则代码/Markdown 被改坏
	return h(cmd)
}

// newEnv 便利命令构造 env（与 Main 里同配置）。
func newEnv(cf *common) *env {
	e := &env{ctx: mainCtx, start: time.Now(), out: json.NewEncoder(os.Stdout)}
	e.out.SetEscapeHTML(false)
	return e
}
