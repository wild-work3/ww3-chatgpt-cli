package cgpt

// sentinel 对抗算法链路（L1→L3）：首页 → prepare → finalize。
//
// 2026-10-14 起 chatgpt.com 会拒绝「请求质量不足」的对话请求：缺失时回 403
// `{"detail":"Unusual activity has been detected from your device"}`，
// 质量低时回**伪装成 404 的** `{"detail":"Model not found"}`（容易误判为模型不存在）。
//
// 三层证据链（缺一层就过不去）：
//  1. TLS 指纹：必须像新版 Chrome/Edge（见 transport.go）；
//  2. HTTP 头族：顺序与取值都要对（见 transport.go）；
//  3. sentinel token：requirements(p) + proofofwork(FNV-1a) + turnstile(挑战 VM)。
//
// 本文件只做第 3 层的编排；PoW 与 VM 分别在 sentinel/pow 与 sentinel/vm。
// 全程纯 Go，不需要浏览器 sidecar（MEIZU16 的 chatgpt2api 用 Playwright，是因为它没做
// 纯 Go 的宿主环境模拟；见 docs/协议.md §3）。

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pyichiban/chatgpt-cli/internal/sentinel/pow"
	"github.com/pyichiban/chatgpt-cli/internal/sentinel/vm"
)

// 两级 sentinel 路径前缀（登录 / 匿名）。
const (
	PathSentinelAuth = "/backend-api/sentinel/chat-requirements"
	PathSentinelAnon = "/backend-anon/sentinel/chat-requirements"
)

var (
	reDataBuild = regexp.MustCompile(`data-build="([^"]*)"`)
	reScriptSrc = regexp.MustCompile(`script\.src = '([^']*)'`)
	reScriptTag = regexp.MustCompile(`src="([^"]*)"`)
	// reErrShape 匹配 VM 内部报错被 btoa 后的形态（"37: TypeError: …"）。
	reErrShape = regexp.MustCompile(`^\d+: `)
)

// HomeInfo 是首页探测结果（L1）。
//
// 它同时是**升级预警指纹**的第一项：data-build 变了说明前端重新发布过，
// 挑战程序与 Turnstile 模块都可能跟着变（见 docs/协议.md §5）。
type HomeInfo struct {
	Status     int
	DataBuild  string   // 首页 data-build（前端构建号）
	Scripts    []string // 首页内联赋值的 script.src 列表
	SDKURL     string   // 第一个 script.src（通常是 sentinel sdk 引导器）
	Cloudflare bool     // 是否被 CF 托管挑战拦住
	HTMLSize   int
}

// FetchHome 抓首页拿 data-build 与 script src（零配额）。
func (t *Transport) FetchHome() (*HomeInfo, error) {
	st, body, err := t.Do("GET", "/", nil, nil)
	if err != nil {
		return nil, err
	}
	info := &HomeInfo{Status: st, HTMLSize: len(body)}
	html := string(body)
	if m := reDataBuild.FindStringSubmatch(html); len(m) > 1 {
		info.DataBuild = m[1]
	}
	for _, m := range reScriptSrc.FindAllStringSubmatch(html, -1) {
		info.Scripts = append(info.Scripts, m[1])
	}
	if len(info.Scripts) == 0 { // 兜底：有些版本用普通 src= 属性
		for _, m := range reScriptTag.FindAllStringSubmatch(html, -1) {
			if strings.Contains(m[1], "/sentinel/") || strings.Contains(m[1], "challenge-platform") {
				info.Scripts = append(info.Scripts, m[1])
			}
		}
	}
	if len(info.Scripts) > 0 {
		info.SDKURL = info.Scripts[0]
	}
	if st != 200 {
		return info, StatusError("GET", "/", st, body)
	}
	// CF 挑战判据（与 MEIZU16 的 _is_cloudflare_challenge 同口径）
	if st == 403 && strings.Contains(strings.ToLower(html), "<html") {
		info.Cloudflare = true
	}
	return info, nil
}

// PowInfo 是 prepare 响应里的 proofofwork 段。
type PowInfo struct {
	Required   bool
	Seed       string
	Difficulty string
}

// TurnstileInfo 是 prepare 响应里的 turnstile 段。
type TurnstileInfo struct {
	Required bool
	DX       string
}

// PrepareInfo 是 prepare 的完整结果。
type PrepareInfo struct {
	Status       int
	PrepareToken string
	Pow          PowInfo
	Turnstile    TurnstileInfo
	Arkose       bool
	// So 是 so 段（当前上游不强制；**这是最好的「即将升级」观测点**）
	So map[string]any
	// Keys 是响应顶层键（升级预警指纹：键集变了说明协议改了）
	Keys []string
	Raw  map[string]any
}

// Prepare 走 sentinel prepare（零配额）。
//
// pToken 是 requirements token（pow.BuildLegacyRequirementsToken 产出）。
func (t *Transport) Prepare(pToken string, anon bool) (*PrepareInfo, error) {
	base := PathSentinelAuth
	if anon {
		base = PathSentinelAnon
	}
	body, _ := json.Marshal(map[string]string{"p": pToken})
	st, m, raw, err := t.doRawJSON("POST", base+"/prepare", body, map[string]string{"content-type": "application/json"})
	if err != nil {
		return nil, err
	}
	pi := &PrepareInfo{Status: st, Raw: m}
	if st != 200 {
		return pi, StatusError("POST", base+"/prepare", st, raw)
	}
	pi.PrepareToken, _ = m["prepare_token"].(string)
	if pw, ok := m["proofofwork"].(map[string]any); ok {
		pi.Pow.Required, _ = pw["required"].(bool)
		pi.Pow.Seed, _ = pw["seed"].(string)
		pi.Pow.Difficulty, _ = pw["difficulty"].(string)
	}
	if ts, ok := m["turnstile"].(map[string]any); ok {
		pi.Turnstile.Required, _ = ts["required"].(bool)
		pi.Turnstile.DX, _ = ts["dx"].(string)
	}
	if ak, ok := m["arkose"].(map[string]any); ok {
		pi.Arkose, _ = ak["required"].(bool)
	}
	if so, ok := m["so"].(map[string]any); ok {
		pi.So = so
	}
	for k := range m {
		pi.Keys = append(pi.Keys, k)
	}
	sort.Strings(pi.Keys)
	if pi.Arkose {
		return pi, NewErr(CNotProven, "上游要求 arkose token（未实现）：请换用非匿名通道或等上游放宽")
	}
	if pi.PrepareToken == "" {
		return pi, NewErr(CUpstream, "prepare 未下发 prepare_token")
	}
	return pi, nil
}

// FinalizeResult 是 finalize 的结果。
type FinalizeResult struct {
	Token       string // 对话用的 sentinel token（一次性！复用即 403）
	SoToken     string // 当前恒空（上游未强制）
	ExpireAfter int64
	ExpireAt    int64
	Keys        []string
}

// Finalize 提交 PoW + Turnstile 换 token（零配额）。
func (t *Transport) Finalize(pi *PrepareInfo, proof, turnstile string, anon bool) (*FinalizeResult, error) {
	base := PathSentinelAuth
	if anon {
		base = PathSentinelAnon
	}
	body, _ := json.Marshal(map[string]string{
		"prepare_token": pi.PrepareToken,
		"proofofwork":   proof,
		"turnstile":     turnstile,
	})
	st, m, raw, err := t.doRawJSON("POST", base+"/finalize", body, map[string]string{"content-type": "application/json"})
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, StatusError("POST", base+"/finalize", st, raw)
	}
	res := &FinalizeResult{}
	res.Token, _ = m["token"].(string)
	res.SoToken, _ = m["so_token"].(string)
	if f, ok := m["expire_after"].(float64); ok {
		res.ExpireAfter = int64(f)
	}
	if f, ok := m["expire_at"].(float64); ok {
		res.ExpireAt = int64(f)
	}
	for k := range m {
		res.Keys = append(res.Keys, k)
	}
	sort.Strings(res.Keys)
	if res.Token == "" {
		return res, NewErr(CUpstream, "finalize 未下发 token（多半是 sentinel 质量不足）")
	}
	return res, nil
}

// Sentinel 是一次完整的 L1→L3 预检结果。
type Sentinel struct {
	Home        *HomeInfo
	ReqToken    string // finalize 下发的 token（一次性）
	Proof       string
	Turnstile   string
	DXOps       int      // dx 指令数
	DXAlias     int      // 浮点别名寄存器数
	DXUnknown   []string // 未知 opcode（非空 = 上游升级，VM 需要更新）
	VMSteps     int
	VMElapsedMs int64
	PowElapsed  int64
	// 分段耗时（毫秒）：定位「首字慢」到底慢在哪一步，也是缓存收益的依据
	HomeMs, PrepareMs, FinalizeMs int64
	HomeCached                    bool // 首页是否走了缓存
	// TokenTTL 是 finalize 下发的 token 寿命（秒）；ExpireAt 是绝对时间（Unix 秒）
	TokenTTL    int64
	TokenExpire int64
	// PrepareKeys / FinalizeKeys / Difficulty / SoPresent 是升级预警指纹
	PrepareKeys  []string
	FinalizeKeys []string
	Difficulty   string
	SoPresent    bool
	// TokenCached / CacheAgeSec 表示本次 token 来自预取缓存（复刻浏览器并行预取）
	TokenCached bool
	CacheAgeSec int64
	// Drift 是跨轮指纹对比结果（见 fingerprint.go）；nil 表示未启用或首轮无基线
	Drift *Drift
}

// Env 是 VM 宿主环境参数（与 transport 的身份一致，否则指纹自相矛盾）。
func (t *Transport) Env() vm.Env {
	return vm.Env{
		UserAgent:      t.UA,
		Language:       "en-US",
		Languages:      "en,en-GB,en-US",
		HardwareConcur: 16,
		ScreenW:        2560,
		ScreenH:        1440,
		HeapLimit:      4395630592,
		TimezoneOffset: -480,
	}
}

// RunSentinel 取一个可用 token：优先消费预取缓存，否则完整跑 L1→L3。
func (t *Transport) RunSentinel(anon bool) (*Sentinel, error) {
	// 0 优先消费预取 token（复刻浏览器行为：上一轮发出对话后已并行预取好）。
	// 命中则整段 L1→L3 都省掉（实测省 1.4~4.8 秒），且不产生任何请求。
	if c, ok := t.takeTokenCache(anon); ok {
		return c, nil
	}
	return t.runSentinelFull(anon)
}

// runSentinelFull 无条件跑完整 L1→L3（预取也走这条）。
//
// **fail-closed**：dx 里出现 Go VM 不认识的 opcode、或指纹结构漂移时立即返回错误，
// 不发对话请求（否则会拿到伪装 404 或封号，既浪费配额又暴露风控）。
func (t *Transport) runSentinelFull(anon bool) (*Sentinel, error) {
	s := &Sentinel{}

	// L1 首页：拿 data-build 与 script src（p token 的 [5] 字段要一个真实 script src）
	// 首页是唯一可缓存的步骤（data-build 在几小时内不会变），见 homecache.go
	t0home := time.Now()
	home, cached, err := t.fetchHomeCached()
	s.Home, s.HomeCached = home, cached
	s.HomeMs = time.Since(t0home).Milliseconds()
	if err != nil {
		return s, err
	}
	if home.Cloudflare {
		return s, NewErr(CTransient, "首页被 Cloudflare 托管挑战拦住（换出口 IP 或带 cf_clearance cookie）")
	}

	// L2 prepare：p token 由 25 字段 config 拼出（PoW 与 VM 的 key 都是它）
	pToken := pow.BuildLegacyRequirementsToken(t.UA, home.Scripts, home.DataBuild, nil)
	t0prep := time.Now()
	pi, err := t.Prepare(pToken, anon)
	s.PrepareMs = time.Since(t0prep).Milliseconds()
	if err != nil {
		return s, err
	}

	// PoW（FNV-1a，纯 Go，6 位 difficulty 也在毫秒级）
	if pi.Pow.Required {
		t0 := time.Now()
		ans, ok := pow.Solve(pi.Pow.Seed, pi.Pow.Difficulty, t.UA, nil)
		s.PowElapsed = time.Since(t0).Milliseconds()
		if !ok {
			return s, NewErr(CUpstream, "PoW 无解（seed=%q difficulty=%q）", pi.Pow.Seed, pi.Pow.Difficulty)
		}
		s.Proof = ans
	}

	// Turnstile（挑战 VM：先离线枚举 opcode 做 fail-closed，再真跑）
	if pi.Turnstile.Required {
		n, direct, alias, err := vm.Analyze(pi.Turnstile.DX, pToken)
		if err != nil {
			return s, NewErr(CUpstream, "dx 解码失败: %v", err)
		}
		s.DXOps, s.DXAlias = n, len(alias)
		for k := range direct {
			if !vm.Supported(k) {
				s.DXUnknown = append(s.DXUnknown, strconv.FormatFloat(k, 'g', -1, 64))
			}
		}
		sort.Strings(s.DXUnknown)
		if len(s.DXUnknown) > 0 {
			return s, NewErr(CNotProven, "dx 出现 Go VM 不认识的 opcode %v（上游升级，需更新 VM）", s.DXUnknown)
		}
		t0 := time.Now()
		tok, steps, err := vm.Solve(pi.Turnstile.DX, pToken, 500, vm.NewWindow(t.Env()))
		s.VMSteps, s.VMElapsedMs = steps, time.Since(t0).Milliseconds()
		if err != nil {
			return s, NewErr(CUpstream, "Turnstile VM 求解失败: %v", err)
		}
		if bad := validateTurnstileToken(tok, pToken); bad != "" {
			return s, NewErr(CUpstream, "Turnstile token 校验不通过: %s（token=%s）", bad, trunc(tok, 120))
		}
		s.Turnstile = tok
	}

	// L3 finalize
	t0fin := time.Now()
	fr, err := t.Finalize(pi, s.Proof, s.Turnstile, anon)
	s.FinalizeMs = time.Since(t0fin).Milliseconds()
	if err != nil {
		return s, err
	}
	s.ReqToken = fr.Token
	s.TokenTTL, s.TokenExpire = fr.ExpireAfter, fr.ExpireAt
	s.PrepareKeys, s.FinalizeKeys = pi.Keys, fr.Keys
	s.Difficulty, s.SoPresent = pi.Pow.Difficulty, len(pi.So) > 0

	// L4 升级预警：与上次快照对比（零额外请求，全用刚拿到的字段）
	cur := fpOf(s)
	drift := diffFingerprint(t.loadFingerprint(), cur, s.DXUnknown)
	s.Drift = drift
	blocked := drift.Level == "block" || drift.Level == "fatal"
	if blocked && !t.AllowDrift {
		// **不能在这里落盘新快照**：一旦覆盖基线，第二次运行就「看不到漂移」了，
		// 门禁只生效一次——这恰好是「升级不自知」的最坏形态。保留旧基线，
		// 让每次调用都拦（直到用户确认 --allow-drift 或更新 VM）。
		return s, NewErr(CNotProven, "上游对抗算法指纹漂移（%s）：%s；已拒绝发送业务请求（确实要继续加 --allow-drift）",
			drift.Level, joinStrings(drift.Reason))
	}
	t.saveFingerprint(cur)
	return s, nil
}

// validateTurnstileToken 复刻 MEIZU16 的 turnstile_result.py 四道拒绝。
//
// 这四道都是**静默失效**的形态：VM 没算出真 token 时不会报错，而是回一个
// 「看起来像 base64」的东西。不校验就会把它当 token 发给上游，换来伪装 404。
func validateTurnstileToken(tok, seed string) string {
	if tok == "" {
		return "空 token"
	}
	if tok == seed {
		return "token == seed（回显了 p，WeakMap 钩子坏了）"
	}
	if isAllDigits(tok) {
		return "纯数字（VM 超时返回步数）"
	}
	if raw, err := base64.StdEncoding.DecodeString(tok); err == nil && reErrShape.MatchString(string(raw)) {
		return "VM 内部报错（base64 解出 'N: …'）"
	}
	return ""
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// doRawJSON 发原始 body 并解析 JSON（DoJSON 的 body 是 any，这里已有 []byte）。
func (t *Transport) doRawJSON(method, path string, body []byte, extra map[string]string) (int, map[string]any, []byte, error) {
	st, b, err := t.Do(method, path, body, extra)
	if err != nil {
		return st, nil, b, err
	}
	var m map[string]any
	if len(b) > 0 {
		_ = json.Unmarshal(b, &m)
	}
	return st, m, b, nil
}
