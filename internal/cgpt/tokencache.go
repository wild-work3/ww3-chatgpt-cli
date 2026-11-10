package cgpt

// sentinel token 预取缓存（账号级，落盘）。
//
// 事实依据（抓包 2026-10-26）：
//   - finalize 下发的 token 名义 TTL 是 **540 秒**，但**只能用一次**，复用即
//     403 `{"detail":"Unusual activity has been detected from your device"}`；
//   - 真实网页在**对话请求发出后 1 秒**（流还没结束）就已经跑完下一轮的 finalize
//     （`0248` 14:05:10 发对话 → `0257` 14:05:11 finalize → `0286` 14:07:05 用它）；
//   - 也就是说浏览器并不是"每轮现场跑 5 步"，而是**并行预取 + 一次性消费**。
//
// 所以本文件复刻的是浏览器行为，不是发明：
//   1. 对话流式进行中，并行跑一遍 L1→L3，把 token 落盘（`prefetch`）；
//   2. 下次调用直接消费落盘 token（**读后立即删**，保证一次性语义）；
//   3. 消费时沿用预取时的 DeviceID，避免"同一 token 换个设备用"这种自相矛盾指纹。
//
// 保守约束：只接受「预取后 TokenMaxAge 内」的 token。浏览器是人在几秒到几分钟内
// 才按发送；把窗口压到 120 秒，宁可多跑一次也不拿过期票去撞风控。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// TokenMaxAge 是落盘 token 的最大可用年龄（秒）。
//
// 名义 TTL 540 秒，这里只认 120 秒：预取到使用之间的间隔越短越像真人，
// 也留足代理抖动与进程启动的余量。
const TokenMaxAge = 120

// tokenCache 是落盘形态。
type tokenCache struct {
	Key        string `json:"key"` // authName 或 "anon"
	Base       string `json:"base"`
	UA         string `json:"ua"`
	DeviceID   string `json:"device_id"`
	DataBuild  string `json:"data_build"`
	ReqToken   string `json:"req_token"`
	Proof      string `json:"proof"`
	Turnstile  string `json:"turnstile"`
	FetchedAt  int64  `json:"fetched_at"`   // Unix 秒（预取时刻）
	TokenTTL   int64  `json:"token_ttl"`    // 上游给的名义 TTL
	DXOps      int    `json:"dx_ops"`
	DXAlias    int    `json:"dx_alias"`
	VMSteps    int    `json:"vm_steps"`
	PowElapsed int64  `json:"pow_ms"`
	// 预取时的分段耗时，用于消费时回填诊断
	HomeMs, PrepareMs, FinalizeMs int64
}

// tokenCachePath 返回 <data>/cache/sentinel-<key>.json。
func (t *Transport) tokenCachePath() string {
	if t.DataDir == "" || t.CacheKey == "" {
		return ""
	}
	return filepath.Join(t.DataDir, "cache", "sentinel-"+sanitizeKey(t.CacheKey)+".json")
}

// sanitizeKey 把账号名压成文件名安全形态（账号名本来就只含字母数字与连字符）。
func sanitizeKey(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			out = append(out, r)
		default:
			out = append(out, '_')
		}
	}
	if len(out) == 0 {
		return "anon"
	}
	return string(out)
}

// takeTokenCache 尝试消费落盘 token（**读后立即删**，保证只用一次）。
//
// 返回 ok=false 表示没有可用缓存，调用方应走完整 L1→L3。
func (t *Transport) takeTokenCache(anon bool) (*Sentinel, bool) {
	path := t.tokenCachePath()
	if path == "" {
		return nil, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	// 无论内容是否可用，先删掉：token 一旦被读到就不能再给别人用
	_ = os.Remove(path)

	var c tokenCache
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, false
	}
	if c.ReqToken == "" || c.Base != t.Base || c.UA != t.UA {
		return nil, false
	}
	age := time.Since(time.Unix(c.FetchedAt, 0)).Seconds()
	if age < 0 || age > TokenMaxAge {
		return nil, false // 太旧：宁可重跑，也不拿过期票撞风控
	}
	// 预取 token 必须伴随一次新鲜的指纹校验（预取本身跑了完整 L1→L3，含指纹对比）。
	// 否则删了指纹文件/改了指纹基线后，光靠缓存就能绕过升级预警。
	if !t.fingerprintFresh() {
		return nil, false
	}
	// 沿用预取时的设备标识（否则 token 与设备指纹自相矛盾）
	if c.DeviceID != "" && anon {
		t.DeviceID = c.DeviceID
	}
	return &Sentinel{
		Home:        &HomeInfo{Status: 200, DataBuild: c.DataBuild},
		ReqToken:    c.ReqToken,
		Proof:       c.Proof,
		Turnstile:   c.Turnstile,
		DXOps:       c.DXOps,
		DXAlias:     c.DXAlias,
		VMSteps:     c.VMSteps,
		PowElapsed:  c.PowElapsed,
		HomeMs:      c.HomeMs,
		PrepareMs:   c.PrepareMs,
		FinalizeMs:  c.FinalizeMs,
		TokenTTL:    c.TokenTTL,
		TokenCached: true,
		CacheAgeSec: int64(age),
	}, true
}

// storeTokenCache 把一次预取结果落盘（原子写 0600）。
func (t *Transport) storeTokenCache(anon bool, s *Sentinel) {
	path := t.tokenCachePath()
	if path == "" || s == nil || s.ReqToken == "" {
		return
	}
	c := tokenCache{
		Key: t.CacheKey, Base: t.Base, UA: t.UA, DeviceID: t.DeviceID,
		DataBuild: func() string {
			if s.Home != nil {
				return s.Home.DataBuild
			}
			return ""
		}(),
		ReqToken: s.ReqToken, Proof: s.Proof, Turnstile: s.Turnstile,
		FetchedAt: time.Now().Unix(), TokenTTL: s.TokenTTL,
		DXOps: s.DXOps, DXAlias: s.DXAlias, VMSteps: s.VMSteps, PowElapsed: s.PowElapsed,
		HomeMs: s.HomeMs, PrepareMs: s.PrepareMs, FinalizeMs: s.FinalizeMs,
	}
	b, err := json.Marshal(c)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// DropTokenCache 主动清掉落盘 token（--no-prefetch 或出错重试前调用）。
func (t *Transport) DropTokenCache() {
	if p := t.tokenCachePath(); p != "" {
		_ = os.Remove(p)
	}
}

// EnsureFresh 在高敏感调用（非匿名对话、生图、上传参考图）**之前**主动做一次
// 升级校验，把「对抗算法已升级」的发现提前到零配额阶段。
//
// 语义：
//   - 已有新鲜 token 且指纹新鲜 → 直接复用（零请求，不消耗任何配额）；
//   - 否则完整跑一遍 L1→L3（零配额，只有 3 次 GET/POST 预检请求）并把结果落盘，
//     供紧随其后的业务请求消费（避免跑两次）。
//
// 返回的 Sentinel 已经过 diffFingerprint 门禁，漂移时会返回 CNotProven 错误。
func (t *Transport) EnsureFresh(anon bool) (*Sentinel, error) {
	if s, ok := t.takeTokenCache(anon); ok {
		return s, nil
	}
	s, err := t.runSentinelFull(anon)
	if err != nil {
		return s, err
	}
	t.storeTokenCache(anon, s)
	return s, nil
}
