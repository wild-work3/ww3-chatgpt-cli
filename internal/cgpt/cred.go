package cgpt

// 凭据：<data>/auths/<凭据标识>.json，ww3 PLUGIN_CLI §5.1 的嵌套形，读兼容扁平形。
//
// chatgpt 的凭据有两类（与 glm 的单一 refresh_token 不同）：
//
//	web    网页会话：access_token(JWT) + session cookie 组 + chatgpt-account-id
//	       续期靠 GET /api/auth/session 的滑动续期（Set-Cookie 90 天），
//	       业务请求（/backend-api/*）**不会**续期。
//	oauth  OAuth RT：refresh_token 打 auth.openai.com/oauth/token 换 access_token。
//	       当前抓包**没有** RT，所以 web 是主路径。
//
// 零 token 落盘（W3-07）：日志/事件里只出现掩码，绝不出现明文。

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 凭据种类。
const (
	CredWeb   = "web"
	CredOAuth = "oauth"
	CredNone  = "none" // 匿名
)

// Credential 是一条凭据。写入固定嵌套形 {"auth":{...},"account":{...}}。
//
// 与旧版 wild-work.exe 的 auths/ 可互换：字段名 camelCase、expiresAt 是 Unix 秒。
type Credential struct {
	AccessToken  string            `json:"accessToken"`
	RefreshToken string            `json:"refreshToken,omitempty"`
	ExpiresAt    int64             `json:"expiresAt"` // Unix 秒；0=未知
	AccountID    string            `json:"accountId,omitempty"`
	UserID       string            `json:"userId,omitempty"`
	DeviceID     string            `json:"deviceId,omitempty"`
	Cookies      map[string]string `json:"cookies,omitempty"` // 网页会话 cookie（含 __Secure-next-auth.session-token.0/.1）
	SessionExp   int64             `json:"sessionExpiresAt,omitempty"`
	Kind         string            `json:"kind,omitempty"` // web | oauth | none
	Nickname     string            `json:"nickname,omitempty"`
	PlanType     string            `json:"planType,omitempty"` // free | plus | team | pro（JWT 里读到的，展示用）

	// Name 是凭据标识（auths/ 文件名去 .json），不落盘（由文件路径决定）。
	Name string `json:"-"`
	// Source 是来源（file / env / anon），用于 warn。
	Source string `json:"-"`
	// unknown 保留不认识的键（与 Python 侧共用文件不丢字段）。
	unknown map[string]json.RawMessage
}

// CredKind 返回凭据种类（缺省按内容推断）。
func (c *Credential) CredKind() string {
	if c == nil {
		return CredNone
	}
	if c.Kind != "" {
		return c.Kind
	}
	if c.RefreshToken != "" {
		return CredOAuth
	}
	if c.AccessToken != "" || len(c.Cookies) > 0 {
		return CredWeb
	}
	return CredNone
}

// AccessExpired 判断 access_token 是否已过期（留 5 分钟余量）。
func (c *Credential) AccessExpired() bool {
	if c == nil || c.ExpiresAt <= 0 {
		return false // 未知过期不算过期（不臆造）
	}
	return time.Now().Add(5 * time.Minute).Unix() >= c.ExpiresAt
}

// AccessExp 返回 access_token 过期时间（Unix 秒，0=未知）。
func (c *Credential) AccessExp() int64 {
	if c == nil {
		return 0
	}
	return c.ExpiresAt
}

// Mask 掩码显示（日志/事件用）。
func Mask(tok string) string {
	if tok == "" {
		return "(empty)"
	}
	if len(tok) <= 8 {
		return "***"
	}
	return tok[:8] + "…(len=" + itoa(len(tok)) + ")"
}

// ── authstore ─────────────────────────────────────────────

// Store 管理 <data>/auths/ 目录。
type Store struct{ Dir string }

// NewStore 打开 <data>/auths（目录懒创建）。
func NewStore(dataDir string) *Store { return &Store{Dir: filepath.Join(dataDir, "auths")} }

// Entry 是 List() 的一行。
type Entry struct {
	Name string
	Cred *Credential
}

// sanitizeName 只留文件名安全字符。
func sanitizeName(name string) string {
	name = strings.TrimSuffix(strings.TrimSpace(name), ".json")
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return b.String()
}

// AuthFileName 由账号标识生成缺省凭据文件名：chatgpt-<sha256 前 12 位>。
//
// 用哈希而不是直接用 email：email 含 @ 与点，做文件名容易踩 shell/路径坑；
// 且 email 属于个人信息，不必出现在文件名里（昵称另存 json 内）。
func AuthFileName(accountID string) string {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return "chatgpt-anon"
	}
	sum := sha256.Sum256([]byte(accountID))
	return "chatgpt-" + hex.EncodeToString(sum[:6])
}

// Path 返回凭据文件路径。
func (s *Store) Path(name string) string {
	return filepath.Join(s.Dir, sanitizeName(name)+".json")
}

// Load 读一条凭据（兼容嵌套形与扁平形）。
func (s *Store) Load(name string) (*Credential, error) {
	name = sanitizeName(name)
	b, err := os.ReadFile(s.Path(name))
	if err != nil {
		return nil, NewErr(CAuth, "凭据 %q 不可读: %v", name, err)
	}
	c, err := ParseCred(b)
	if err != nil {
		return nil, err
	}
	c.Name, c.Source = name, "file"
	return c, nil
}

// ParseCred 解析凭据文件（嵌套形优先，扁平形兼容）。
func ParseCred(b []byte) (*Credential, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, NewErr(CAuth, "凭据文件不是合法 JSON: %v", err)
	}
	c := &Credential{unknown: map[string]json.RawMessage{}}
	// 嵌套形：{"auth":{...},"account":{...}}
	if raw, ok := top["auth"]; ok {
		if err := json.Unmarshal(raw, c); err != nil {
			return nil, NewErr(CAuth, "凭据 auth 节点解析失败: %v", err)
		}
		if acc, ok := top["account"]; ok {
			var a struct {
				UID      string `json:"uid"`
				Nickname string `json:"nickname"`
			}
			_ = json.Unmarshal(acc, &a)
			if c.UserID == "" {
				c.UserID = a.UID
			}
			if c.Nickname == "" {
				c.Nickname = a.Nickname
			}
		}
		for k := range top {
			if k != "auth" && k != "account" {
				c.unknown[k] = top[k]
			}
		}
		return c, nil
	}
	// 扁平形：顶层直接是凭据字段（CPA 面板格式）
	if err := json.Unmarshal(b, c); err != nil {
		return nil, NewErr(CAuth, "凭据文件解析失败: %v", err)
	}
	return c, nil
}

// Save 原子写入（tmp+rename，0600）。
//
// 嵌套形固定为 {"auth":{...},"account":{uid,nickname}}，与旧版 wild-work.exe 可互换。
func (s *Store) Save(name string, c *Credential) error {
	name = sanitizeName(name)
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return NewErr(CAuth, "创建 auths 目录失败: %v", err)
	}
	acct := map[string]any{}
	if c.UserID != "" {
		acct["uid"] = c.UserID
	}
	if c.Nickname != "" {
		acct["nickname"] = c.Nickname
	}
	// 保留不认识的键（与 Python 侧共用文件不丢字段）
	authNode := map[string]any{}
	b, _ := json.Marshal(c)
	_ = json.Unmarshal(b, &authNode)
	for k, v := range c.unknown {
		authNode[k] = v
	}
	out, err := json.MarshalIndent(map[string]any{"auth": authNode, "account": acct}, "", "  ")
	if err != nil {
		return NewErr(CAuth, "序列化凭据失败: %v", err)
	}
	tmp := s.Path(name) + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return NewErr(CAuth, "写临时凭据失败: %v", err)
	}
	if err := os.Rename(tmp, s.Path(name)); err != nil {
		_ = os.Remove(tmp)
		return NewErr(CAuth, "替换凭据文件失败: %v", err)
	}
	c.Name = name
	return nil
}

// List 列出全部凭据（离线，不碰网络）。
func (s *Store) List() (entries []Entry, bad []string, err error) {
	des, err := os.ReadDir(s.Dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, NewErr(CAuth, "读 auths 目录失败: %v", err)
	}
	for _, de := range des {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(de.Name(), ".json")
		c, err := s.Load(name)
		if err != nil {
			bad = append(bad, de.Name())
			continue
		}
		entries = append(entries, Entry{Name: name, Cred: c})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries, bad, nil
}

// FirstUsable 返回第一条未过期凭据（未指定 --auth 时的自动选择）。
func (s *Store) FirstUsable() *Credential {
	entries, _, _ := s.List()
	for _, e := range entries {
		if !e.Cred.AccessExpired() {
			return e.Cred
		}
	}
	if len(entries) > 0 {
		return entries[0].Cred // 都过期也给第一条，让上游报 401（不静默换匿名）
	}
	return nil
}

// Delete 删除凭据文件。
func (s *Store) Delete(name string) error {
	if err := os.Remove(s.Path(name)); err != nil {
		return NewErr(CAuth, "删除凭据 %q 失败: %v", name, err)
	}
	return nil
}

// FindByUID 按 UserID / AccountID 找凭据（accounts.remove --uid 用）。
func (s *Store) FindByUID(uid string) (*Entry, error) {
	entries, _, _ := s.List()
	for i := range entries {
		if entries[i].Cred.UserID == uid || entries[i].Cred.AccountID == uid {
			return &entries[i], nil
		}
	}
	return nil, NewErr(CUsage, "未找到 uid=%s 的凭据", uid)
}

// ── 从 Cookie 串解析 ──────────────────────────────────────

// ParseCookieString 把浏览器复制的整条 Cookie 串解析成 map。
//
// 用户从 DevTools 复制的一般是 `a=1; b=2; __Secure-next-auth.session-token.0=xxx; …`。
func ParseCookieString(s string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

// CookieString 把 map 还原成 Cookie 头（顺序按 key 排序，保证可复现）。
//
// 注意：**不用于日常请求**——日常请求靠 tls-client 的 cookie jar 自动管理
// （手写 Cookie 头会覆盖 jar，导致上游 Set-Cookie 的新值带不回来）。
// 这里只用于「一次性灌进 jar」与「持久化到凭据文件」。
func CookieString(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, "; ")
}

// JWTExp 从 JWT 里解 exp（Unix 秒）。解析失败返回 0（未知，不臆造）。
func JWTExp(tok string) int64 {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return 0
	}
	payload, err := b64urlDecode(parts[1])
	if err != nil {
		return 0
	}
	var m struct {
		Exp int64 `json:"exp"`
		Iat int64 `json:"iat"`
	}
	if json.Unmarshal(payload, &m) != nil {
		return 0
	}
	return m.Exp
}

// JWTInfo 解 JWT 的常用字段（只用于展示与判断，不验签）。
func JWTInfo(tok string) (email, planType, accountID string, iat, exp int64) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return
	}
	payload, err := b64urlDecode(parts[1])
	if err != nil {
		return
	}
	var m map[string]any
	if json.Unmarshal(payload, &m) != nil {
		return
	}
	// 字段有两套位置：老的平铺（acct_id/plan_type/email），新的命名空间嵌套
	// （https://api.openai.com/auth 与 /profile）——实测 Codex 签发的 token 只给后者。
	auth, _ := m["https://api.openai.com/auth"].(map[string]any)
	prof, _ := m["https://api.openai.com/profile"].(map[string]any)
	pick := func(flatKey, nsKey string) string {
		if s, ok := m[flatKey].(string); ok && s != "" {
			return s
		}
		if s, ok := auth[nsKey].(string); ok {
			return s
		}
		return ""
	}
	email, _ = m["email"].(string)
	if email == "" {
		email, _ = prof["email"].(string)
	}
	planType = pick("plan_type", "chatgpt_plan_type")
	accountID = pick("acct_id", "chatgpt_account_id")
	if f, ok := m["iat"].(float64); ok {
		iat = int64(f)
	}
	if f, ok := m["exp"].(float64); ok {
		exp = int64(f)
	}
	return
}

// JWTUserID 解 user_id（user-xxx），用于展示与凭据命名。
func JWTUserID(tok string) string {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := b64urlDecode(parts[1])
	if err != nil {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(payload, &m) != nil {
		return ""
	}
	if auth, ok := m["https://api.openai.com/auth"].(map[string]any); ok {
		if s, ok := auth["chatgpt_user_id"].(string); ok {
			return s
		}
		if s, ok := auth["user_id"].(string); ok {
			return s
		}
	}
	if s, ok := m["sub"].(string); ok {
		return s
	}
	return ""
}

// JWTName 解 display name（profile.name）。
func JWTName(tok string) string {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := b64urlDecode(parts[1])
	if err != nil {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(payload, &m) != nil {
		return ""
	}
	if prof, ok := m["https://api.openai.com/profile"].(map[string]any); ok {
		if s, ok := prof["name"].(string); ok {
			return s
		}
	}
	return ""
}

// b64urlDecode 解 base64url（JWT 段无填充）。
func b64urlDecode(s string) ([]byte, error) {
	if m := len(s) % 4; m != 0 {
		s += strings.Repeat("=", 4-m)
	}
	return base64URLDecode(s)
}

// NewUUID 生成 v4 UUID（不引第三方库）。
func NewUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("00000000-0000-4000-8000-%012x", time.Now().UnixNano()&0xFFFFFFFFFFFF)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
