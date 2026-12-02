package channel

// 控制面方法：models.list / config.schema / accounts.* / auth.* / stats.get。
// 形状以 ww3 protocol 的 authflow / meta 结构为准（glm-ext 同款语义）。
//
// chatgpt 与 glm 在控制面的三处实质差异：
//  1. 模型清单**能拉上游真实表**（`/backend-api/models`，匿名走 `/backend-anon/models`），
//     不像 glm 只能静态表；但清单不可信（gpt-5-6 会被静默路由到 gpt-6），所以
//     `capabilities` 一律不置 true（不臆造），真实路由只有 server_ste_metadata 能证实。
//  2. 凭据是 **web 会话**（cookie + access_token），不是单一 refresh_token：
//     续期走 `GET /api/auth/session`（唯一滑动续期点），没有 refresh_token。
//  3. 登录方式 = `form`（粘贴 DevTools 的 Cookie + Authorization）+ `none`（匿名通道）。

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	"github.com/wild-work3/ww3-protocol/authflow"
	"github.com/wild-work3/ww3-protocol/jsonl"
	"github.com/wild-work3/ww3-protocol/meta"
	"github.com/wild-work3/ww3-protocol/stat"
)

// MethodWeb / MethodNone 本渠道的两种登录方式标识。
const (
	MethodWeb  = "web"
	MethodNone = "none"
)

// 匿名虚拟账号：chatgpt 匿名通道（无凭据）在 core 账号池里的代表。
// 凭据不落盘；chat.generate 拿到这个 account_uid 时 resolveCred 找不到对应凭据文件，
// 自动回落匿名通道（与 kilo/oczen 的恒定匿名虚拟账号同一机制，见 W3-58 共享 auths 认领）。
const (
	AnonymousUID      = "chatgpt-anonymous"
	AnonymousNickname = "匿名通道"
)

// anonymousAccountInfo 构造匿名虚拟账号的 AccountInfo（accounts.list 恒包含它）。
func anonymousAccountInfo(region string) meta.AccountInfo {
	if region = NormalizeRegion(region); region != RegionAnon {
		region = RegionAnon // 匿名账号只服务匿名实例，前缀恒为 chatgpt-anon
	}
	return meta.AccountInfo{
		UID: AnonymousUID, Nickname: AnonymousNickname, Status: "ok",
		LoginKind: MethodNone, ChannelID: region, Region: region,
		Prefixes: []string{region}, AuthFile: AnonymousUID,
	}
}

// fallbackModels 是上游模型清单拉不到时的兜底（实测 11 个模型里的稳定子集）。
// 只用于 `models --list` 与离线场景；能联网时一律以上游为准。
var fallbackModels = []struct{ Slug, Title string }{
	{"gpt-6", "GPT-6"},
	{"gpt-6-mini", "GPT-6 mini"},
	{"gpt-6-t-mini", "GPT-6 Thinking mini"},
	{"auto", "Auto"},
}

// ModelsList 返回模型清单。
//
// params: {"config": {...}, "anon": bool}（anon 由 config 或凭据推断）。
// 上游清单里的 slug 已带 `chatgpt/` 命名空间前缀（core 的 Router.Resolve 第 ④ 级靠它反查渠道）。
func (ch *Channel) ModelsList(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	ch.mergeParamsConfig(params) // W3-73：core 下发的代理等配置
	var p struct {
		UID    string          `json:"uid"`
		Config json.RawMessage `json:"config"`
	}
	_ = json.Unmarshal(params, &p)
	c, err := ch.Client(ctx, p.UID, p.Config)
	if err != nil {
		return nil, mapClientErr(err)
	}
	defer c.Close()

	models := make([]meta.ModelInfo, 0, 12)
	upstream, mErr := c.T.Models(c.Anon())
	if mErr != nil {
		// 上游拉不到不算失败：回兜底表并在 note 说明（面板不能因为网络抖动变空）
		for _, m := range fallbackModels {
			models = append(models, meta.ModelInfo{ID: ch.Prefix() + m.Slug, Name: m.Title,
				Efforts: cgpt.Efforts(), DefaultEffort: cgpt.EffortAuto})
		}
		return mustJSON(map[string]any{
			"models": models, "default": ch.Prefix() + "auto",
			"note": "上游模型清单拉取失败（" + mErr.Error() + "），已回退到内置表",
		}), nil
	}
	for _, m := range upstream {
		models = append(models, meta.ModelInfo{
			ID: ch.Prefix() + m.Slug, Name: m.Title,
			// 不置 Capabilities：上游没给逐模型能力标记，实测 gpt-5-6 会被静默路由到 gpt-6
			//
			// 思考档位（W3-32）：本渠道只有 off|auto|on 三档（free 号 11 个模型的
			// thinking_efforts 全是 []、configurable_thinking_effort 全是 false，
			// settings/user 的 backend_reasoning_effort 也只有 ["instant"]）。
			// auto 是缺省（与浏览器默认行为一致）。
			Efforts:       cgpt.Efforts(),
			DefaultEffort: cgpt.EffortAuto,
		})
	}
	out := map[string]any{"models": models, "default": ch.Prefix() + "auto"}
	if c.Anon() {
		out["note"] = "当前为匿名通道：可用 gpt-6 / gpt-6-mini，不支持生图与参考图"
	}
	if ch.Anonymous() {
		// 匿名实例只暴露上游**真实存在**的模型：其余 slug 会被静默路由到 gpt-6，
		// 列表里列出来等于骗人（用户选了 gpt-6-t-mini 结果跑的是 gpt-6，实测）。
		kept := make([]meta.ModelInfo, 0, 4)
		for _, m := range models {
			switch strings.TrimPrefix(m.ID, ch.Prefix()) {
			case "gpt-6", "gpt-6-mini", "auto":
				kept = append(kept, m)
			}
		}
		out["models"] = kept
		out["note"] = "匿名通道（无需登录）：仅 gpt-6 / gpt-6-mini / auto 真实可用，" +
			"不支持生图与参考图，单条约 24K token 上限。要用完整模型与生图请用「ChatGPT」渠道登录账号"
	}
	return mustJSON(out), nil
}

// ConfigSchema 返回 config.json / --config / channel_config 的字段说明。
func (ch *Channel) ConfigSchema(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	ch.mergeParamsConfig(params) // W3-73：core 下发的代理等配置
	return mustJSON(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"auth": map[string]any{"type": "string", "title": "凭据标识",
				"description": "auths 目录下的凭据文件名（去 .json）；留空则用第一条可用凭据，都没有就走匿名通道"},
			"base_url": map[string]any{"type": "string", "title": "上游基址", "default": cgpt.BaseURL,
				"description": "一般不改；联调 mock 时指到本地"},
			"proxy": map[string]any{"type": "string", "title": "出站代理",
				"description": "支持 socks5h:// 与 http://；chatgpt 对出口 IP 敏感（cf_clearance 绑 IP），换代理要重新登录"},
			"tls_profile": map[string]any{"type": "string", "title": "TLS 指纹档", "default": cgpt.DefaultTLSProfile,
				"description": "bogdanfinn/tls-client 的 profile 名（chrome_146/chrome_150/chrome_152…）。必须与 UA 版本大体一致"},
			"identity": map[string]any{"type": "string", "title": "身份族", "default": cgpt.DefaultIdentity,
				"enum":        []string{cgpt.IdentityCodex, cgpt.IdentityLegacy},
				"description": "codex = 真实网页的 Codex webview 身份（推荐）；legacy = chatgpt2api 那套老网页身份"},
			"timeout": map[string]any{"type": "integer", "title": "非流式请求超时（秒）", "default": 60,
				"description": "流式不受此限制（靠 idle 看门狗）；sentinel 每轮预检约 3~6 秒"},
			"region": map[string]any{"type": "string", "title": "渠道能力面",
				"enum": []string{ID, RegionAnon}, "default": ID,
				"description": "chatgpt = 登录通道（用 auths 里的凭据，支持生图/完整模型）；" +
					"chatgpt-anon = 匿名通道（无需凭据，仅 gpt-6/gpt-6-mini，不支持生图）。" +
					"两者是不同渠道实例，模型前缀也不同（chatgpt/ 与 chatgpt-anon/）"},
			"anon": map[string]any{"type": "boolean", "title": "强制匿名", "default": false,
				"description": "忽略本地凭据走匿名通道（对话/搜索可用，生图与参考图不可用）"},
			"debug": map[string]any{"type": "boolean", "title": "调试日志", "default": false,
				"description": "把 sentinel 每步耗时与 VM 指令数打到日志（不含任何 token）"},
		},
		"note": "chatgpt 渠道无需 api_key；凭据是 web 会话（cookie + access_token），" +
			"续期只靠 GET /api/auth/session（业务请求不续期）。每轮对话都会重走 sentinel 五步，" +
			"首字天然慢 3~6 秒。不支持 systemone.decide 与签到。",
	}), nil
}

// AccountsList 列举账号：恒定包含匿名虚拟账号，其后是 auths 目录里的真实凭据（离线，不碰网络）。
func (ch *Channel) AccountsList(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	ch.mergeParamsConfig(params) // W3-73：core 下发的代理等配置
	entries, bad, err := ch.store.List()
	if err != nil {
		return nil, errf("server", "channel", "读取 auths 失败: %v", err)
	}
	// 账号清单按渠道实例**分区**（W3-75）：
	//   - 匿名实例（region=chatgpt-anon）：只有匿名虚拟账号，不看 auths；
	//   - 登录实例（region=chatgpt）：只有真实凭据，**不含**匿名账号
	//     （否则登录渠道在没凭据时也能跑，用户以为在用自己账号）。
	accounts := make([]meta.AccountInfo, 0, len(entries)+1)
	if ch.Anonymous() {
		accounts = append(accounts, anonymousAccountInfo(ch.RegionName()))
	}
	for _, e := range entries {
		if ch.Anonymous() {
			break // 匿名实例不列真实凭据
		}
		status := "ok"
		switch {
		case e.Cred.AccessExpired():
			status = "session_dead" // access_token 过期且无 refresh_token
		case e.Cred.CredKind() == cgpt.CredNone:
			status = "disabled"
		}
		accounts = append(accounts, meta.AccountInfo{
			UID: e.Cred.UserID, Nickname: e.Cred.Nickname, Status: status,
			LoginKind: MethodWeb, ExpiresAt: expText(e.Cred.ExpiresAt),
			ChannelID: ch.RegionName(), Region: ch.RegionName(),
			Prefixes: []string{ch.RegionName()}, AuthFile: e.Name,
		})
	}
	out := map[string]any{"accounts": accounts}
	if len(bad) > 0 {
		out["bad_files"] = bad
	}
	if !ch.Anonymous() && len(entries) == 0 {
		out["note"] = "暂无登录凭据。想免登录使用请改用「ChatGPT 匿名」渠道（对话/搜索可用，生图不可用）"
	}
	return mustJSON(out), nil
}

// AccountsResourceDetail 返回额度明细（走 limits_progress，零配额）。
//
// params: {auth_file|uid}。匿名通道回空数组并说明。
func (ch *Channel) AccountsResourceDetail(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	ch.mergeParamsConfig(params) // W3-73：core 下发的代理等配置
	var p struct {
		AuthFile string          `json:"auth_file"`
		UID      string          `json:"uid"`
		Config   json.RawMessage `json:"config"`
	}
	_ = json.Unmarshal(params, &p)
	name := p.AuthFile
	if name == "" && p.UID != "" {
		if e, err := ch.store.FindByUID(p.UID); err == nil {
			name = e.Name
		}
	}
	c, err := ch.Client(ctx, name, p.Config)
	if err != nil {
		return nil, mapClientErr(err)
	}
	defer c.Close()
	if c.Anon() {
		return mustJSON(map[string]any{"items": []any{},
			"note": "匿名通道无账号额度（有 IP 级软限制，但不暴露计数）"}), nil
	}
	limits, lerr := c.T.Limits()
	if lerr != nil {
		return nil, mapClientErr(lerr)
	}
	items := make([]meta.ResourceItem, 0, len(limits))
	for _, l := range limits {
		remain := float64(l.Remaining)
		items = append(items, meta.ResourceItem{
			Name: l.FeatureName, Remain: &remain, Unit: "times",
			Usable: l.Remaining > 0, Key: "chatgpt:" + l.FeatureName,
			ExpireAt: l.ResetAfter, // reset_after 是「何时重置」，不是到期日，字段语义见 note
		})
	}
	return mustJSON(map[string]any{
		"items": items,
		"note":  "expire_at 是上游给的 reset_after（额度重置时刻），不是到期日；单位是次数不是 credits",
	}), nil
}

// AccountsRefresh 续期凭据。
//
// 两条路（见 docs/协议.md §4）：
//   - web 会话（本渠道主路径）：GET /api/auth/session，**唯一滑动续期点**，
//     全量持久化 Set-Cookie（session-token.0/.1 两段缺一不可），顺带拿新 accessToken。
//   - oauth：有 refresh_token 时打 auth.openai.com/oauth/token（RT 会轮换，必须落盘）。
//
// 只回事实（expires_at / 昵称），**绝不回 token**（W3-19 凭据绝不过 IPC）。
func (ch *Channel) AccountsRefresh(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	ch.mergeParamsConfig(params) // W3-73：core 下发的代理等配置
	var p struct {
		AuthFile string          `json:"auth_file"`
		UID      string          `json:"uid"`
		Config   json.RawMessage `json:"config"`
	}
	_ = json.Unmarshal(params, &p)
	if p.UID == AnonymousUID || p.AuthFile == AnonymousUID {
		return mustJSON(map[string]any{"ok": true, "message": "匿名通道无需刷新（无凭据，恒定可用）"}), nil
	}
	name := p.AuthFile
	if name == "" && p.UID != "" {
		if e, err := ch.store.FindByUID(p.UID); err == nil {
			name = e.Name
		}
	}
	if name == "" {
		return nil, errf("bad_params", "request", "需要 auth_file 或 uid（匿名通道无需续期）")
	}
	// 续期必须用真实凭据，不能被 anon 覆盖
	c, err := cgpt.Open(cgpt.Config{
		DataDir: ch.Data, AuthName: name, BaseURL: ch.baseOr(), Proxy: ch.cfgStr("proxy"),
		Profile: ch.profileOr(), Identity: ch.identityOr(), Insecure: ch.Insecure, Debug: ch.Debug,
		Timeout: AtoiDefault(ch.cfgStr("timeout"), 60),
	})
	if err != nil {
		return nil, mapClientErr(err)
	}
	defer c.Close()

	switch c.Cred.CredKind() {
	case cgpt.CredOAuth:
		at, rt, exp, oerr := cgpt.RefreshOAuth(c.Cred.RefreshToken, cgpt.OAuthClientIDWeb,
			ch.cfgStr("proxy"), ch.Insecure)
		if oerr != nil {
			return nil, mapClientErr(oerr)
		}
		if perr := c.PersistOAuth(at, rt, exp); perr != nil {
			return nil, errf("server", "channel", "轮换后的 refresh_token 落盘失败（内存与磁盘不一致，下次启动会拿旧值）: %v", perr)
		}
	case cgpt.CredWeb:
		sr, serr := c.T.RefreshSession()
		if serr != nil {
			return nil, mapClientErr(serr)
		}
		if perr := c.PersistSession(sr); perr != nil {
			return nil, errf("server", "channel", "续期后的会话 cookie 落盘失败: %v", perr)
		}
	default:
		return nil, errf("session_dead", "account", "凭据 %s 无可续期材料（既无 refresh_token 也无 web 会话）", name)
	}
	// 回读落盘后的凭据事实
	cred, lerr := ch.store.Load(name)
	if lerr != nil {
		return nil, errf("server", "channel", "续期后回读凭据失败: %v", lerr)
	}
	return mustJSON(map[string]any{
		"auth_file": name, "ok": true,
		"expires_at": expText(cred.ExpiresAt), "credential_kind": cred.CredKind(),
		"nickname": cred.Nickname,
	}), nil
}

// expText Unix 秒 → RFC3339；0 返回空串（未知）。
func expText(unix int64) string {
	if unix <= 0 {
		return ""
	}
	return time.Unix(unix, 0).UTC().Format(time.RFC3339)
}

// AccountsRemove 删除凭据文件。params: {auth_file|uid}。
func (ch *Channel) AccountsRemove(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	ch.mergeParamsConfig(params) // W3-73：core 下发的代理等配置
	var p struct {
		AuthFile string `json:"auth_file"`
		UID      string `json:"uid"`
	}
	_ = json.Unmarshal(params, &p)
	if p.UID == AnonymousUID || p.AuthFile == AnonymousUID {
		return nil, errf("bad_params", "request", "匿名通道是虚拟账号（无凭据文件），无需删除")
	}
	name := p.AuthFile
	if name == "" && p.UID != "" {
		e, err := ch.store.FindByUID(p.UID)
		if err != nil {
			return nil, errf("not_found", "account", "未找到 uid=%s 的凭据", p.UID)
		}
		name = e.Name
	}
	if name == "" {
		return nil, errf("bad_params", "request", "需要 auth_file 或 uid")
	}
	if err := ch.store.Delete(name); err != nil {
		return nil, errf("server", "channel", "删除凭据失败: %v", err)
	}
	return mustJSON(map[string]any{"removed": name}), nil
}

// ── authflow（form + none 两种范式） ────────────────────────

// AuthMethods 本渠道的登录方式。
//
// **只返回网页凭据粘贴（web）**：匿名通道已拆成独立的渠道实例 `chatgpt-anon`
// （W3-75 定案 2），它是一个**开箱即用的免费通道**（W3-78），不需要在账号页
// 添加，也不需要在登录弹窗里选——所以这里不再列出 `none` 方式。
// （留着会让「＋ ChatGPT」的弹窗里出现「匿名通道（无需登录）」卡片，
// 用户以为要靠它才能用匿名，实际它已经自动就绪。）
func (ch *Channel) AuthMethods(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	ch.mergeParamsConfig(params) // W3-73：core 下发的代理等配置
	return mustJSON(authflow.MethodsResult{Region: ID, Methods: authMethodsRaw(),
		Note: "本渠道没有 refresh_token：web 凭据续期只靠 GET /api/auth/session（业务请求不续期）"}), nil
}

// MethodFields 返回指定方式的 Forms 字段（auth.begin 直接回带，免前端再跑一次 auth.methods）。
func MethodFields(method string) map[string]any {
	for _, m := range authMethodsRaw() {
		if m.ID == method {
			return m.Fields
		}
	}
	return nil
}

// authMethodsRaw 本渠道对用户展示的登录方式（auth.methods 与 auth.begin 共用一份）。
//
// 匿名（none）**不在表内**：匿名通道是独立实例 `chatgpt-anon` 且开箱即用（W3-78）。
// 但 `auth.begin` 仍接受 `method=none`（保底兼容：CLI 与旧配置里可能直接传它），
// 见 AuthBegin 的分支判断——那是能力，不是入口。
func authMethodsRaw() []authflow.Method {
	return []authflow.Method{
		{
			ID: MethodWeb, Type: authflow.TypeForm, Label: "粘贴浏览器凭据", Default: true, Region: ID,
			Description: "在浏览器登录 chatgpt.com 后，从 DevTools 任意 /backend-api 请求里复制 " +
				"Cookie 与 Authorization 头（Bearer 后的 access_token）粘贴进来。" +
				"凭据有效期约 9.6 天，之后靠 GET /api/auth/session 滑动续期（90 天）。",
			Fields: map[string]any{
				"cookie": map[string]any{"type": "string", "title": "Cookie（整条）",
					"format": "password", "required": true,
					"description": "形如 `a=1; b=2; ...`，含 __Secure-next-auth.session-token.0/.1 两段"},
				"access_token": map[string]any{"type": "string", "title": "access_token",
					"format": "password", "required": false,
					"description": "Authorization: Bearer 后面那段 JWT；留空则只靠 cookie（部分接口会 401）"},
				"name": map[string]any{"type": "string", "title": "凭据标识（可选）",
					"required": false, "description": "留空自动用 chatgpt-<account_id 哈希前 12 位>"},
			},
		},
	}
}

// flowParams auth.* 的统一入参。
type flowParams struct {
	FlowID string            `json:"flow_id"`
	Method string            `json:"method"`
	Region string            `json:"region"`
	Values map[string]string `json:"values"`
	// 顶层平铺字段是 auth.finish 的简化姿势（CLI 直接粘，免包 values）
	Cookie      string `json:"cookie"`
	AccessToken string `json:"access_token"`
	Name        string `json:"name"`
}

// loginFlow 定义见 flowstore.go（已落盘）。

// AuthBegin 发起登录：form 与 none 都是同步返回 waiting_input。
func (ch *Channel) AuthBegin(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	ch.mergeParamsConfig(params) // W3-73：core 下发的代理等配置
	var p flowParams
	_ = json.Unmarshal(params, &p)
	if p.Method == "" {
		p.Method = MethodWeb
	}
	if p.Method != MethodWeb && p.Method != MethodNone {
		return nil, errf("bad_params", "request", "未知登录方式 %q（支持 %s / %s）", p.Method, MethodWeb, MethodNone)
	}
	f, err := ch.flows.create(p.Method)
	if err != nil {
		return nil, errf("server", "channel", "登录流程落盘失败: %v", err)
	}
	hint := "把浏览器 DevTools 里的 Cookie 与 access_token 用 auth.finish 提交"
	if p.Method == MethodNone {
		hint = "匿名通道无需提交任何凭据，可直接开始对话"
	}
	return mustJSON(authflow.BeginResult{
		FlowID: f.ID, Type: authflow.TypeForm, Method: f.Method,
		State: string(authflow.StateWaitingInput), Prompt: hint,
		Fields:    MethodFields(f.Method), // W3-73：form 型必须把表单字段回给前端，否则 UI 里无处可填
		ExpiresAt: expText(f.ExpiresAt),
	}), nil
}

// AuthStatus 查询登录进度。
func (ch *Channel) AuthStatus(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	ch.mergeParamsConfig(params) // W3-73：core 下发的代理等配置
	var p flowParams
	_ = json.Unmarshal(params, &p)
	if p.FlowID == "" {
		return nil, errf("bad_params", "request", "缺少 flow_id")
	}
	f, ok := ch.flows.load(p.FlowID)
	if !ok {
		return nil, errf("not_found", "request", "登录流程 %s 不存在或已过期", p.FlowID)
	}
	return mustJSON(authflow.StatusResult{
		State: f.State, Hint: f.Hint, NextPollMS: 0, Account: f.Account, Error: f.Error,
	}), nil
}

// AuthFinish 提交凭据（values.cookie / values.access_token，或顶层平铺字段）。
//
// form 范式：导入即校验（GET /backend-api/me 零配额探一次），成功才算 success。
func (ch *Channel) AuthFinish(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	ch.mergeParamsConfig(params) // W3-73：core 下发的代理等配置
	var p flowParams
	_ = json.Unmarshal(params, &p)
	if p.FlowID == "" {
		return nil, errf("bad_params", "request", "缺少 flow_id")
	}
	f, ok := ch.flows.load(p.FlowID)
	if !ok {
		return nil, errf("not_found", "request", "登录流程 %s 不存在或已过期", p.FlowID)
	}
	cookie, at, name := p.Cookie, p.AccessToken, p.Name
	if p.Values != nil {
		if v := p.Values["cookie"]; v != "" {
			cookie = v
		}
		if v := p.Values["access_token"]; v != "" {
			at = v
		}
		if v := p.Values["name"]; v != "" {
			name = v
		}
	}

	if f.Method == MethodNone {
		a := anonymousAccountInfo(ch.RegionName())
		f.State, f.Hint = authflow.StateSuccess, "匿名通道已就绪（无需凭据）"
		f.Account = &authflow.Account{
			UID: a.UID, Nickname: a.Nickname, ChannelID: a.ChannelID, Region: a.Region,
			LoginKind: MethodNone, AuthFile: a.AuthFile,
		}
		_ = ch.flows.save(f)
		return mustJSON(authflow.StatusResult{State: f.State, Hint: f.Hint, Account: f.Account}), nil
	}
	if strings.TrimSpace(cookie) == "" {
		return nil, errf("bad_params", "request", "缺少 cookie（从 DevTools 复制整条 Cookie 头）")
	}
	c, err := cgpt.Open(cgpt.Config{
		DataDir: ch.Data, BaseURL: ch.baseOr(), Proxy: ch.cfgStr("proxy"),
		Profile: ch.profileOr(), Identity: ch.identityOr(), Insecure: ch.Insecure, Debug: ch.Debug,
		Timeout: 60,
	})
	if err != nil {
		return nil, mapClientErr(err)
	}
	defer c.Close()
	cred, ierr := c.ImportWeb(cookie, at, name)
	if ierr != nil {
		f.State, f.Error = authflow.StateFailed, &authflow.Error{Kind: "bad_params", Message: ierr.Error()}
		_ = ch.flows.save(f)
		return mustJSON(authflow.StatusResult{State: f.State, Error: f.Error}), nil
	}
	// 导入即校验：me 是零配额端点，只验证鉴权是否可用。
	// **必须先验活再落盘**（W3-73）：早前 ImportWeb 内部就 Save，导致无效凭据也被写入 auths，
	// 用户看到「登录失败但凭据文件却存在」，下次 accounts.list 还把它当真账号导入。
	//
	// **必须先 ApplyCred 再 Me()**（W3-75）：否则 Me() 是不带 Bearer 的匿名请求，
	// 上游同样回 200（`ua-...` 匿名会话），会被 LoggedIn() 判为「凭据无效」。
	// 实测：直接在命令行用同一个 token 调 /backend-api/me 是 200 + 正常用户对象，
	// 而插件里这一步没挂凭据 ⇒ 永远报无效。
	c.ApplyCred(cred)
	if _, merr := c.T.Me(); merr != nil {
		f.State = authflow.StateFailed
		f.Error = &authflow.Error{Kind: "session_dead", Message: "凭据校验失败（GET /backend-api/me）: " + merr.Error()}
		_ = ch.flows.save(f)
		return mustJSON(authflow.StatusResult{State: f.State, Error: f.Error}), nil
	}
	if serr := c.SaveCred(cred, cred.Name); serr != nil {
		f.State, f.Error = authflow.StateFailed, &authflow.Error{Kind: "server", Message: "凭据落盘失败: " + serr.Error()}
		_ = ch.flows.save(f)
		return mustJSON(authflow.StatusResult{State: f.State, Error: f.Error}), nil
	}
	f.State = authflow.StateSuccess
	f.Hint = "凭据已落盘：" + cred.Name
	f.Account = &authflow.Account{
		UID: cred.UserID, Nickname: cred.Nickname, ChannelID: ID, Region: ID,
		ExpiresAt: expText(cred.ExpiresAt), LoginKind: MethodWeb, AuthFile: cred.Name,
	}
	_ = ch.flows.save(f)
	return mustJSON(authflow.StatusResult{State: f.State, Hint: f.Hint, Account: f.Account}), nil
}

// AuthCancel 取消登录。
func (ch *Channel) AuthCancel(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	ch.mergeParamsConfig(params) // W3-73：core 下发的代理等配置
	var p flowParams
	_ = json.Unmarshal(params, &p)
	if p.FlowID == "" {
		return nil, errf("bad_params", "request", "缺少 flow_id")
	}
	f, ok := ch.flows.load(p.FlowID)
	if !ok {
		return nil, errf("not_found", "request", "登录流程 %s 不存在或已过期", p.FlowID)
	}
	f.State, f.Hint = authflow.StateCancelled, "已取消"
	_ = ch.flows.save(f)
	return mustJSON(authflow.StatusResult{State: f.State, Hint: f.Hint}), nil
}

// StatsGet 返回流水汇总。params: {days 缺省 7}。
func (ch *Channel) StatsGet(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	ch.mergeParamsConfig(params) // W3-73：core 下发的代理等配置
	var p struct {
		Days int `json:"days"`
	}
	_ = json.Unmarshal(params, &p)
	if p.Days <= 0 {
		p.Days = 7
	}
	if ch.stat == nil {
		return mustJSON(map[string]any{"days": p.Days, "records": []any{}, "daily": []any{}}), nil
	}
	recs := ch.stat.Query(p.Days)
	sort.Slice(recs, func(i, j int) bool { return recs[i].TS < recs[j].TS })
	return mustJSON(map[string]any{"days": p.Days,
		"summary": stat.Summarize(recs), "daily": ch.stat.DailyRows()}), nil
}

// ── 配置取值助手（避免各处重复判空） ───────────────────────

// mergeParamsConfig 把 IPC params 里的 `config` 合进 ch.cfg（W3-73）。
//
// **这一步不能省**：core 是渠道路由与代理的权威，渠道配置只经 IPC 下发；
// 而插件 `--data` 是共享数据根，它的 `config.json` 里根本没有 core 段的 proxy。
// 历史教训（陷阱 20 同类）：只读本地 config.json 的路径会在 core 配了代理时
// 仍直连上游——表现是「对话能用、登录不能」（因为登录走的是另一条分支）。
// 只合并非空字符串键，避免把本地配置洗成空值。
func (ch *Channel) mergeParamsConfig(params jsonl.RawMessage) {
	var p struct {
		Config map[string]any `json:"config"`
	}
	if len(params) == 0 || json.Unmarshal(params, &p) != nil || len(p.Config) == 0 {
		return
	}
	if ch.cfg == nil {
		ch.cfg = map[string]any{}
	}
	for k, v := range p.Config {
		if s, ok := v.(string); ok && s == "" {
			continue // 空串视为未设置，不覆盖本地值
		}
		ch.cfg[k] = v
	}
}

func (ch *Channel) baseOr() string {
	if ch.Base != "" {
		return ch.Base
	}
	return ch.cfgStr("base_url")
}

func (ch *Channel) profileOr() string {
	if ch.Profile != "" {
		return ch.Profile
	}
	if v := ch.cfgStr("tls_profile"); v != "" {
		return v
	}
	return cgpt.DefaultTLSProfile
}

func (ch *Channel) identityOr() string {
	if ch.Identity != "" {
		return ch.Identity
	}
	if v := ch.cfgStr("identity"); v != "" {
		return v
	}
	return cgpt.DefaultIdentity
}
