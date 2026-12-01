package cgpt

// 账号面：会话续期 / 用户信息 / 额度 / 模型清单。
//
// 两个**零配额**端点特别有用（CLI 的 `quota` 命令就是它们）：
//
//	POST /backend-api/conversation/init   → limits_progress（各功能余量）
//	GET  /backend-api/wham/usage          → rate_limit / credits / spend_control
//
// 续期只有一条路：`GET /api/auth/session`。
// 它会 Set-Cookie 重发 `__Secure-next-auth.session-token.0/.1`（Max-Age=7776000 = 90 天，
// 每次跟着请求时刻往后推），**业务请求（/backend-api/*）一个 Set-Cookie 都不下发**。
// 所以「正常对话就能保活」是错的，必须显式调它。

import (
	"encoding/json"
	"net/url"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

// 账号端点。
const (
	PathSession    = "/api/auth/session"
	PathMe         = "/backend-api/me"
	PathWhamUsage  = "/backend-api/wham/usage"
	PathModels     = "/backend-api/models"
	PathAnonModels = "/backend-anon/models"
	// OAuth 续期（有 refresh_token 时走这条，与 web 会话是两条独立路）
	OAuthTokenURL = "https://auth.openai.com/oauth/token"
	// OAuthClientID 是网页/Codex 客户端使用的 client_id。
	// 抓包里的 JWT 的 aud/client_id 是 app_X8zY6vW2pQ9tR3dE7nK1jL5gH；
	// chatgpt2api 写的是 app_2SKx67EdpoN0G6j64rFvigXD（平台侧），两者不同，
	// 刷新时必须用**签发该 token 的那个 client_id**。
	OAuthClientIDWeb   = "app_X8zY6vW2pQ9tR3dE7nK1jL5gH"
	OAuthClientIDPlatf = "app_2SKx67EdpoN0G6j64rFvigXD"
)

// UserInfo 是 /backend-api/me 的结果。
type UserInfo struct {
	Email       string `json:"email"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	PhoneNumber string `json:"phone_number,omitempty"`
}

// Me 取当前用户信息（零配额）。
//
// **不能只看 HTTP 200**：`/backend-api/me` 对「无凭据/无效凭据」也回 200，内容是匿名会话对象
// （`id:"ua-<uuid>"`、`email:""`），于是任何假 cookie 都会被当成「验活成功」——
// 登录向导于是报 success、把无效凭据写进 auths，用户看到「登录成功但对话失败」（W3-73）。
//
// 判据：200 之外还要能识别出**真实已登录会话**——
//   - `id` 存在且**不以 `ua-` 开头**（`ua-` 是匿名用户 id 前缀；实测无凭据即回此形态）；
//   - 或 `email` 非空（已登录账号必有）。
// 两者都不满足即视为「凭据无效」（session_dead），比“200 即通过”保守得多。
func (t *Transport) Me() (*UserInfo, error) {
	st, m, raw, err := t.DoJSON("GET", PathMe, nil, nil)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, StatusError("GET", PathMe, st, raw)
	}
	u := &UserInfo{}
	j, _ := json.Marshal(m)
	_ = json.Unmarshal(j, u)
	if !u.LoggedIn() {
		return nil, NewErr(CAuth, "凭据无效（%s 回了匿名会话：id=%q email=%q）：cookie/access_token 不完整或已过期", PathMe, u.ID, u.Email)
	}
	return u, nil
}

// LoggedIn 判断 /backend-api/me 的结果是不是**已登录用户**（而非匿名会话）。
func (u *UserInfo) LoggedIn() bool {
	if u == nil {
		return false
	}
	if u.Email != "" {
		return true
	}
	return u.ID != "" && !strings.HasPrefix(u.ID, "ua-")
}

// SessionResult 是 /api/auth/session 的结果。
type SessionResult struct {
	Status      int
	AccessToken string
	Expires     string
	PlanType    string
	AccountID   string
	UserID      string
	Email       string
	Nickname    string
	// Cookies 是响应里的 Set-Cookie 合并结果（session-token.0/.1 等）
	Cookies map[string]string
	// Raw 便于排查（不含敏感字段时使用）
	Raw map[string]any
}

// RefreshSession 打 /api/auth/session，触发**滑动续期**并拿最新 access_token。
//
// 不带 Authorization（只靠 cookie）；返回的 Set-Cookie 必须全量持久化，
// 否则下次启动用旧 session-token 会 401。
func (t *Transport) RefreshSession() (*SessionResult, error) {
	// 该端点不需要 Bearer；临时摘掉再恢复，避免上游把「带 Bearer 的 session 请求」判异常
	savedTok, savedAcc := t.AccessToken, t.AccountID
	t.AccessToken, t.AccountID = "", ""
	defer func() { t.AccessToken, t.AccountID = savedTok, savedAcc }()

	resp, err := t.doRaw("GET", PathSession, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := readAllMaybeGzip(resp)
	r := &SessionResult{Status: resp.StatusCode, Cookies: map[string]string{}}
	// Set-Cookie：同名的多条取最后一条（.0/.1 是不同名，都要）
	for _, ck := range resp.Header.Values("set-cookie") {
		name, val := cookieNameValue(ck)
		if name != "" {
			r.Cookies[name] = val
		}
	}
	if resp.StatusCode != 200 {
		return r, StatusError("GET", PathSession, resp.StatusCode, body)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return r, NewErr(CUpstream, "/api/auth/session 返回非 JSON: %s", Trunc(string(body), 300))
	}
	r.Raw = m
	r.AccessToken = str(m["accessToken"])
	r.Expires = str(m["expires"])
	if acc, ok := m["account"].(map[string]any); ok {
		r.PlanType = str(acc["planType"])
		r.AccountID = str(acc["id"])
	}
	if u, ok := m["user"].(map[string]any); ok {
		r.UserID = str(u["id"])
		r.Email = str(u["email"])
		r.Nickname = str(u["name"])
	}
	if r.AccessToken == "" {
		return r, NewErr(CAuth, "/api/auth/session 未返回 accessToken（会话已失效，需重新登录）")
	}
	return r, nil
}

// ApplySession 把续期结果写回 Transport（后续请求用新 token / 新账号头）。
func (t *Transport) ApplySession(r *SessionResult) {
	if r == nil {
		return
	}
	if r.AccessToken != "" {
		t.AccessToken = r.AccessToken
	}
	if r.AccountID != "" {
		t.AccountID = r.AccountID
	}
}

// RefreshOAuth 用 refresh_token 换 access_token（路 A，与 web 会话无关）。
//
// 上游会**轮换 refresh_token**：返回的新 RT 必须落盘，否则下次拿旧 RT 会 401
// （chatgpt2api 在这一点上有专门注释）。
func RefreshOAuth(refreshToken, clientID, proxy string, insecure bool) (accessToken, newRefresh string, expiresIn int64, err error) {
	if refreshToken == "" {
		return "", "", 0, NewErr(CAuth, "没有 refresh_token，无法走 OAuth 续期")
	}
	if clientID == "" {
		clientID = OAuthClientIDWeb
	}
	// 该端点不需要 TLS 指纹伪装（auth.openai.com 不查），但走同一代理
	tr, err := NewTransport(&Transport{Base: "https://auth.openai.com", Proxy: proxy, Insecure: insecure, Identity: IdentityLegacy})
	if err != nil {
		return "", "", 0, err
	}
	defer tr.Close()
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientID)
	st, body, err := tr.Do("POST", "/oauth/token", []byte(form.Encode()), map[string]string{
		"content-type": "application/x-www-form-urlencoded",
		"accept":       "application/json",
	})
	if err != nil {
		return "", "", 0, err
	}
	if st != 200 {
		e := StatusError("POST", "/oauth/token", st, body)
		e.Code = CAuth
		return "", "", 0, e
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return "", "", 0, NewErr(CAuth, "oauth/token 返回非 JSON: %s", Trunc(string(body), 300))
	}
	accessToken = str(m["access_token"])
	newRefresh = str(m["refresh_token"])
	if newRefresh == "" {
		newRefresh = refreshToken
	}
	if f, ok := m["expires_in"].(float64); ok {
		expiresIn = int64(f)
	}
	if accessToken == "" {
		return "", "", 0, NewErr(CAuth, "oauth/token 未返回 access_token")
	}
	return accessToken, newRefresh, expiresIn, nil
}

// Usage 是 /backend-api/wham/usage 的结果（零配额）。
type Usage struct {
	UserID    string `json:"user_id"`
	AccountID string `json:"account_id"`
	Email     string `json:"email"`
	PlanType  string `json:"plan_type"`
	RateLimit struct {
		Allowed       bool `json:"allowed"`
		LimitReached  bool `json:"limit_reached"`
		PrimaryWindow *struct {
			UsedPercent        float64 `json:"used_percent"`
			LimitWindowSeconds int64   `json:"limit_window_seconds"`
			ResetAfterSeconds  int64   `json:"reset_after_seconds"`
			ResetAt            int64   `json:"reset_at"`
		} `json:"primary_window"`
		SecondaryWindow any `json:"secondary_window"`
	} `json:"rate_limit"`
	Credits struct {
		HasCredits bool `json:"has_credits"`
	} `json:"credits"`
	Raw map[string]any `json:"-"`
}

// WhamUsage 查用量与限额（零配额）。
func (t *Transport) WhamUsage() (*Usage, error) {
	st, m, raw, err := t.DoJSON("GET", PathWhamUsage, nil, nil)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, StatusError("GET", PathWhamUsage, st, raw)
	}
	u := &Usage{Raw: m}
	j, _ := json.Marshal(m)
	_ = json.Unmarshal(j, u)
	return u, nil
}

// ModelInfo 是模型清单的一项。
type ModelInfo struct {
	Slug        string   `json:"slug"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	MaxTokens   int64    `json:"max_tokens"`
	Tags        []string `json:"tags"`
	// Categories 归属（如 gpt_5_auto）
	Categories []string `json:"-"`
}

// Models 拉模型清单（登录 /backend-api/models，匿名 /backend-anon/models）。
//
// 实测（free 号）11 个模型，但**只有 gpt-6 / gpt-6-mini 是真模型**：
// gpt-5-6 / gpt-5-6-mini / gpt-5-3-mini / auto 都会被静默路由到 gpt-6。
// 真实路由结果只有 server_ste_metadata.model_slug 能证实，清单不可信。
func (t *Transport) Models(anon bool) ([]ModelInfo, error) {
	p := PathModels
	if anon {
		p = PathAnonModels + "?iim=false&is_gizmo=false"
	} else {
		p = PathModels + "?iim=false&include_icons=false&is_gizmo=false"
	}
	st, m, raw, err := t.DoJSON("GET", p, nil, nil)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, StatusError("GET", p, st, raw)
	}
	var out []ModelInfo
	// 形状一：{"models":[{slug,…}]}
	if arr, ok := m["models"].([]any); ok {
		for _, it := range arr {
			if im, ok := it.(map[string]any); ok {
				out = append(out, modelOf(im))
			}
		}
	}
	// 形状二：{"categories":[{models:[…]}]}（新形状，带分组）
	if cats, ok := m["categories"].([]any); ok {
		seen := map[string]bool{}
		for _, it := range cats {
			cm, ok := it.(map[string]any)
			if !ok {
				continue
			}
			catID := str(cm["id"])
			if catID == "" {
				catID = str(cm["slug"])
			}
			arr, _ := cm["models"].([]any)
			for _, mi := range arr {
				mm, ok := mi.(map[string]any)
				if !ok {
					continue
				}
				mi2 := modelOf(mm)
				if mi2.Slug == "" || seen[mi2.Slug] {
					continue
				}
				seen[mi2.Slug] = true
				mi2.Categories = append(mi2.Categories, catID)
				out = append(out, mi2)
			}
		}
	}
	return out, nil
}

func modelOf(m map[string]any) ModelInfo {
	mi := ModelInfo{
		Slug:        firstStr(m, "slug", "id", "model_slug"),
		Title:       firstStr(m, "title", "name"),
		Description: str(m["description"]),
	}
	if f, ok := m["max_tokens"].(float64); ok {
		mi.MaxTokens = int64(f)
	}
	if arr, ok := m["tags"].([]any); ok {
		for _, t := range arr {
			if s, ok := t.(string); ok {
				mi.Tags = append(mi.Tags, s)
			}
		}
	}
	return mi
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// Limits 返回当前各功能余量（零配额，走 conversation/init）。
func (t *Transport) Limits() ([]LimitItem, error) {
	md, err := t.ConvInit("", nil)
	if err != nil {
		return nil, err
	}
	var out []LimitItem
	if lp, ok := md["limits_progress"].([]any); ok {
		for _, it := range lp {
			if im, ok := it.(map[string]any); ok {
				out = append(out, LimitItem{
					FeatureName: str(im["feature_name"]),
					Remaining:   int(i64(im["remaining"])),
					ResetAfter:  str(im["reset_after"]),
				})
			}
		}
	}
	return out, nil
}

// cookieNameValue 从一条 Set-Cookie 头里抠 name=value。
func cookieNameValue(setCookie string) (string, string) {
	s := strings.TrimSpace(setCookie)
	if i := strings.IndexByte(s, ';'); i >= 0 {
		s = s[:i]
	}
	k, v, ok := strings.Cut(s, "=")
	if !ok {
		return "", ""
	}
	return strings.TrimSpace(k), strings.TrimSpace(v)
}

// AccessExpiry 返回当前 access_token 的过期时间（Unix 秒，0=未知）。
func (t *Transport) AccessExpiry() int64 { return JWTExp(t.AccessToken) }

// NowUnix 便于外部算剩余时长。
func NowUnix() int64 { return time.Now().Unix() }

// doRaw 发一个原始请求并返回未读的响应（RefreshSession 用，要读 Set-Cookie）。
func (t *Transport) doRaw(method, path string, body []byte) (*fhttp.Response, error) {
	req, err := t.newReq(method, t.Base+path, body, nil)
	if err != nil {
		return nil, err
	}
	resp, err := t.cli.Do(req)
	if err != nil {
		return nil, NewErr(CUpstream, "%s %s 请求失败: %v", method, path, err)
	}
	return resp, nil
}
