package cgpt

// Client 把「凭据解析 + 传输层 + 内核操作」组装成一个入口。
//
// 凭据选择顺序（与 glm2cli 的 W3Store 语义一致，只是多了一层匿名）：
//
//	1. --auth <name>            → auths/<name>.json
//	2. channel_config.auth      → 同上（core 传下来的）
//	3. channel_config 里的内联凭据（access_token / cookies）
//	4. auths/ 目录里第一条未过期的
//	5. 都没有 → 匿名（Anon=true；能力矩阵不同，见 docs/对齐评估.md）

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	fhttp "github.com/bogdanfinn/fhttp"
)

// Config 是内核层配置（来自 CLI 开关或 IPC 的 channel_config）。
type Config struct {
	DataDir   string `json:"-"`
	AuthName  string `json:"auth,omitempty"`
	BaseURL   string `json:"base_url,omitempty"`
	Proxy     string `json:"proxy,omitempty"`
	Timeout   int    `json:"timeout,omitempty"`
	Profile   string `json:"tls_profile,omitempty"`
	Identity  string `json:"identity,omitempty"`
	Insecure  bool   `json:"insecure,omitempty"`
	Debug     bool   `json:"debug,omitempty"`
	// 以下三项允许把凭据直接写在 channel_config 里（core 场景一般不这么用）
	AccessToken string            `json:"access_token,omitempty"`
	Cookies     map[string]string `json:"cookies,omitempty"`
	AccountID   string            `json:"account_id,omitempty"`
	// Anon 强制匿名（CLI 不再暴露 --anon；空 --auth 即匿名，此字段留给 core 下发）
	Anon bool `json:"anon,omitempty"`
	// Prefetch 为真时，对话发出后并行预取下一轮 sentinel token（缺省开，见 tokencache.go）
	Prefetch bool `json:"prefetch,omitempty"`
	// AllowDrift 为真时，指纹漂移只警告不拦（缺省 fail-closed）
	AllowDrift bool `json:"allow_drift,omitempty"`
}

// Client 是一次进程生命周期的内核客户端。
type Client struct {
	T     *Transport
	Cred  *Credential // nil = 匿名
	Store *Store
	Cfg   Config
}

// Open 按配置打开客户端（不联网）。
func Open(cfg Config) (*Client, error) {
	c := &Client{Cfg: cfg}
	if cfg.DataDir != "" {
		c.Store = NewStore(cfg.DataDir)
	}
	var cred *Credential
	if !cfg.Anon {
		cred = c.resolveCred(cfg)
	}
	c.Cred = cred
	anon := cred == nil

	t := &Transport{
		Base:      cfg.BaseURL,
		Profile:   cfg.Profile,
		Identity:  cfg.Identity,
		Proxy:     cfg.Proxy,
		Debug:     cfg.Debug,
		Insecure:  cfg.Insecure,
		DataDir:   cfg.DataDir,
		Prefetch:  cfg.Prefetch,
		AllowDrift: cfg.AllowDrift,
	}
	// 缓存分桶键：有凭据按凭据名（多账号各存各的 token），否则匿名
	if cred != nil && cred.Name != "" {
		t.CacheKey = cred.Name
	} else {
		t.CacheKey = "anon"
	}
	if cred != nil {
		t.AccessToken = cred.AccessToken
		t.AccountID = cred.AccountID
		if cred.DeviceID != "" {
			t.DeviceID = cred.DeviceID
		}
	}
	tr, err := NewTransport(t)
	if err != nil {
		return nil, err
	}
	// 把凭据里的 cookie 灌进 jar（**不手写 Cookie 头**：jar 才能带回上游 Set-Cookie）
	if cred != nil && len(cred.Cookies) > 0 {
		tr.SeedCookies(cred.Cookies)
	}
	c.T = tr
	// 匿名身份与登录身份的 UA/头族不同（匿名链路不带 Bearer / chatgpt-account-id）
	_ = anon
	return c, nil
}

// Anon 当前是否匿名。
func (c *Client) Anon() bool { return c.Cred == nil }

// resolveCred 按 §文件头 的顺序选凭据。
//
// **AuthName == "" 就是匿名**（m04639 #2）：不再有 --anon 开关，也不再自动
// 拿 auths 目录第一条。想用本地凭据就显式 --auth <name>，或 --auth auto 让它自动挑。
func (c *Client) resolveCred(cfg Config) *Credential {
	// 1 显式名字
	if cfg.AuthName != "" && cfg.AuthName != "auto" && c.Store != nil {
		if cr, err := c.Store.Load(cfg.AuthName); err == nil {
			return cr
		}
	}
	// 2 内联凭据
	if cfg.AccessToken != "" || len(cfg.Cookies) > 0 {
		cr := &Credential{
			AccessToken: cfg.AccessToken,
			Cookies:     cfg.Cookies,
			AccountID:   cfg.AccountID,
			Kind:        CredWeb,
			Source:      "config",
		}
		if cr.AccessToken != "" {
			cr.ExpiresAt = JWTExp(cr.AccessToken)
		}
		return cr
	}
	// 3 auths/ 第一条未过期（仅 --auth auto）
	if c.Store != nil && cfg.AuthName == "auto" {
		if cr := c.Store.FirstUsable(); cr != nil {
			return cr
		}
	}
	return nil
}

// SeedCookies 把 cookie 灌进 jar（一次性；之后由 jar 自动管理）。
func (t *Transport) SeedCookies(m map[string]string) {
	if t.cli == nil || len(m) == 0 {
		return
	}
	u, err := url.Parse(t.Base + "/")
	if err != nil {
		return
	}
	cks := make([]*fhttp.Cookie, 0, len(m))
	for k, v := range m {
		cks = append(cks, &fhttp.Cookie{Name: k, Value: v, Domain: u.Hostname(), Path: "/"})
	}
	t.cli.SetCookies(u, cks)
}

// Close 释放连接。
func (c *Client) Close() {
	if c != nil && c.T != nil {
		c.T.Close()
	}
}

// ── 凭据落盘（续期后写回） ────────────────────────────────

// PersistSession 把 /api/auth/session 的续期结果写回凭据文件。
//
// 必须全量持久化 Set-Cookie（session-token.0/.1 是**两段**，缺一段就废），
// 否则下次启动用旧值会 401。
func (c *Client) PersistSession(sr *SessionResult) error {
	if c.Cred == nil || c.Store == nil {
		return NewErr(CAuth, "匿名/无凭据状态下无需持久化会话")
	}
	if sr.AccessToken != "" {
		c.Cred.AccessToken = sr.AccessToken
		if exp := JWTExp(sr.AccessToken); exp > 0 {
			c.Cred.ExpiresAt = exp
		}
	}
	if sr.AccountID != "" {
		c.Cred.AccountID = sr.AccountID
	}
	if sr.UserID != "" {
		c.Cred.UserID = sr.UserID
	}
	if sr.Nickname != "" {
		c.Cred.Nickname = sr.Nickname
	}
	if c.Cred.Cookies == nil {
		c.Cred.Cookies = map[string]string{}
	}
	for k, v := range sr.Cookies {
		c.Cred.Cookies[k] = v
	}
	c.Cred.Kind = CredWeb
	name := c.Cred.Name
	if name == "" {
		name = AuthFileName(c.Cred.AccountID)
	}
	return c.Store.Save(name, c.Cred)
}

// PersistOAuth 把 OAuth 续期结果写回凭据文件。
//
// refresh_token 会被上游轮换：新 RT 必须落盘，否则下次拿旧 RT 直接 401。
func (c *Client) PersistOAuth(accessToken, refreshToken string, expiresIn int64) error {
	if c.Cred == nil || c.Store == nil {
		return NewErr(CAuth, "无凭据状态无需持久化")
	}
	c.Cred.AccessToken = accessToken
	if refreshToken != "" {
		c.Cred.RefreshToken = refreshToken
	}
	if expiresIn > 0 {
		c.Cred.ExpiresAt = NowUnix() + expiresIn
	} else if exp := JWTExp(accessToken); exp > 0 {
		c.Cred.ExpiresAt = exp
	}
	c.Cred.Kind = CredOAuth
	name := c.Cred.Name
	if name == "" {
		name = AuthFileName(c.Cred.AccountID)
	}
	return c.Store.Save(name, c.Cred)
}

// ── 从网页复制的凭据导入 ─────────────────────────────────

// ImportWeb 从「DevTools 里复制的 Cookie 串 + Authorization 头」构造凭据并落盘。
//
// 这是给用户手工导入的入口（没有 OAuth RT 时唯一可行的路）。
// 会自动从 access_token 里解出 accountId / email / plan 用于展示。
func (c *Client) ImportWeb(cookieStr, accessToken, name string) (*Credential, error) {
	cks := ParseCookieString(cookieStr)
	if accessToken == "" {
		return nil, NewErr(CUsage, "缺少 access_token（DevTools 里 Authorization: Bearer 后面那段）")
	}
	accessToken = strings.TrimPrefix(strings.TrimSpace(accessToken), "Bearer ")
	email, plan, acct, iat, exp := JWTInfo(accessToken)
	_ = iat
	cr := &Credential{
		AccessToken: accessToken,
		Cookies:     cks,
		AccountID:   acct,
		UserID:      JWTUserID(accessToken),
		Kind:        CredWeb,
		ExpiresAt:   exp,
		Nickname:    email,
		PlanType:    plan,
		Source:      "import",
	}
	if nm := JWTName(accessToken); nm != "" {
		cr.Nickname = nm // 显示名优先用 profile.name（Chong KS），email 只作兜底
	}
	if cr.Nickname == "" {
		cr.Nickname = plan
	}
	// 从 cookie 里补 device id（oai-did 是会话粘性的关键之一）
	if did := cks["oai-did"]; did != "" {
		cr.DeviceID = did
	}
	if name == "" {
		name = AuthFileName(acct)
		if acct == "" {
			name = AuthFileName(email)
		}
	}
	if c.Store == nil {
		return nil, NewErr(CUsage, "导入凭据需要 --data 指定数据目录")
	}
	if err := c.Store.Save(name, cr); err != nil {
		return nil, err
	}
	return cr, nil
}

// LoadConfigFile 读 <data>/config.json（可选；缺失不算错误）。
//
// 与 glm2cli 的 channel.New 同语义：文件损坏也容忍，只是配置为空。
func LoadConfigFile(dataDir string) map[string]any {
	if dataDir == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(dataDir, "config.json"))
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

// MergeChannelConfig 把 IPC 传来的 channel_config 合进 Config。
//
// **这一步不能省**：chat.generate 的渠道配置在 GenerateRequest.ChannelConfig，
// 不在 params.config；漏合并会导致 proxy/base_url 全丢、基址回落到真实上游。
func MergeChannelConfig(cfg *Config, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var m Config
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	if m.AuthName != "" {
		cfg.AuthName = m.AuthName
	}
	if m.BaseURL != "" {
		cfg.BaseURL = m.BaseURL
	}
	if m.Proxy != "" {
		cfg.Proxy = m.Proxy
	}
	if m.Timeout > 0 {
		cfg.Timeout = m.Timeout
	}
	if m.Profile != "" {
		cfg.Profile = m.Profile
	}
	if m.Identity != "" {
		cfg.Identity = m.Identity
	}
	if m.Insecure {
		cfg.Insecure = true
	}
	if m.Debug {
		cfg.Debug = true
	}
	if m.AccessToken != "" {
		cfg.AccessToken = m.AccessToken
	}
	if len(m.Cookies) > 0 {
		cfg.Cookies = m.Cookies
	}
	if m.AccountID != "" {
		cfg.AccountID = m.AccountID
	}
	if m.Anon {
		cfg.Anon = true
	}
}
