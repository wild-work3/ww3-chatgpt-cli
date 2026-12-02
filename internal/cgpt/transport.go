package cgpt

// HTTP 传输层：TLS 指纹 + 头族 + 代理 + SSE 读取。
//
// 为什么必须换 TLS 库：2026-10-14 起 chatgpt.com 会把 TLS 指纹（JA3/JA4）与 HTTP 头族
// 交叉校验，标准库 crypto/tls 的 ClientHello 直接被判低可信（表现为伪装 404 或
// 403 Unusual activity）。tls-client 用 utls 复刻真实浏览器的 ClientHello。
//
// 身份两套（都能过，但**不能混用**，混用自相矛盾）：
//   IdentityCodex  —— Codex webview（originator: Codex Browser + x-openai-web-frontend:
//                    codex_webview）。当前真实网页走这套，是默认值。
//   IdentityLegacy —— 旧版网页身份（带 sec-ch-ua-full-version-list 等）。MEIZU16 的
//                    chatgpt2api 用这套，仍可用。
//
// 代理：chatgpt.com 在国内不可直连，必须配 --proxy（实测 socks5h 可用）。

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

// 身份标识。
const (
	IdentityCodex  = "codex"  // Codex webview（默认）
	IdentityLegacy = "legacy" // 旧版网页
)

// 默认常量（实测于 2026-10-26）。
const (
	BaseURL = "https://chatgpt.com"

	// UAEdge151 是抓包里的真实 UA（Codex webview 用 Edge）。
	UAEdge151 = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/151.0.0.0 Safari/537.36 Edg/151.0.0.0"
	// UAChrome146 是 MEIZU16 chatgpt2api 用的 UA（旧版网页身份）。
	UAChrome146 = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"

	SecChUaEdge151   = `"Not=A?Brand";v="99", "Microsoft Edge";v="151", "Chromium";v="151"`
	SecChUaChrome146 = `"Chromium";v="146", "Google Chrome";v="146", "Not/A)Brand";v="99"`

	// 默认 TLS 档。Edge 是 Chromium 派生，同版本 ClientHello 与 Chrome 几乎一致，
	// 差异只在 HTTP 层 sec-ch-ua ⇒ 用 chrome_152 配 Edge 151 UA 是对的。
	DefaultTLSProfile = "chrome_152"
	DefaultIdentity   = IdentityCodex
	DefaultTimeout    = 60 * time.Second
)

// Transport 是一次进程生命周期的 HTTP 客户端（含 cookie jar）。
//
// 并发安全：tls-client 本身并发安全；DeviceID/SessionID 只读。
type Transport struct {
	Base      string
	Profile   string // tls-client profile 名（chrome_152 / chrome_146 / chrome_131…）
	Identity  string // IdentityCodex | IdentityLegacy
	UA        string
	SecChUa   string
	DeviceID  string // oai-device-id / oai-did
	SessionID string // oai-session-id（旧版身份用）
	Proxy     string
	Debug     bool
	// AccessToken 非空时每个请求都带 Authorization: Bearer
	AccessToken string
	// AccountID 非空时带 chatgpt-account-id（登录链路必需）
	AccountID string
	// Insecure 跳过 TLS 校验（仅本地抓包调试）
	Insecure bool
	// DataDir 非空时启用磁盘缓存（<data>/cache/），空则全走内存
	DataDir string
	// CacheKey 是缓存分桶键：账号名（多账号各存各的 token）或 "anon"。
	// 空则禁用 token 预取缓存与指纹快照（首页缓存不受影响）。
	CacheKey string
	// Prefetch 为真时，对话发出后并行预取下一轮 sentinel token（复刻真实网页行为）。
	// 见 tokencache.go 顶部的抓包依据。
	Prefetch bool
	// AllowDrift 为真时指纹漂移只警告不拦（缺省 fail-closed，见 fingerprint.go）
	AllowDrift bool

	mu  sync.Mutex
	cli tls_client.HttpClient
	// stream 是**流式专用**客户端：与 cli 同一套 TLS 指纹/头族/代理/cookie jar，
	// 但 `http.Client.Timeout = 0`（无总超时）。
	//
	// 为什么必须分开（W3-74，实测踩过）：tls-client 的 WithTimeoutSeconds 直接嗂给
	// `http.Client.Timeout`，而后者是**整个请求**（含响应体读取）的超时 ⇒ 长回答会在
	// 60s 处被无声掐断，表现为 `stream_truncated: net/http: request canceled
	// (Client.Timeout or context cancellation while reading body)`
	// （实测 63.5s 断流，已生成的正文全部作废）。dev 仓同类记录见其 internal/chatgpt/transport.go。
	//
	// 反过来也**不能**把 cli 的 timeout 直接改成 0：tls-client v1.16.x 的代理 CONNECT
	// dialer 无条件 `SetDeadline(now + Timeout)`，0 会让隧道在写出前就 i/o timeout
	// （v1.17.x 才修成 `if c.Timeout > 0`）。所以保留两个 client。
	stream tls_client.HttpClient
}

// NewTransport 创建传输层（不联网）。
func NewTransport(t *Transport) (*Transport, error) {
	if t.Base == "" {
		t.Base = BaseURL
	}
	t.Base = strings.TrimRight(t.Base, "/")
	if t.Profile == "" {
		t.Profile = DefaultTLSProfile
	}
	if t.Identity == "" {
		t.Identity = DefaultIdentity
	}
	if t.UA == "" {
		if t.Identity == IdentityCodex {
			t.UA, t.SecChUa = UAEdge151, SecChUaEdge151
		} else {
			t.UA, t.SecChUa = UAChrome146, SecChUaChrome146
		}
	}
	if t.SecChUa == "" {
		if t.Identity == IdentityCodex {
			t.SecChUa = SecChUaEdge151
		} else {
			t.SecChUa = SecChUaChrome146
		}
	}
	if t.DeviceID == "" {
		t.DeviceID = NewUUID()
	}
	if t.SessionID == "" {
		t.SessionID = NewUUID()
	}
	prof, ok := profiles.MappedTLSClients[t.Profile]
	if !ok {
		return nil, NewErr(CUsage, "未知 TLS 指纹档 %q（可用 chrome_146/chrome_150/chrome_152/chrome_131…）", t.Profile)
	}
	// cookie jar 必须在两个 client 间共享，否则流式请求看不到非流式请求建立的会话
	jar := tls_client.NewCookieJar()
	opts := []tls_client.HttpClientOption{
		tls_client.WithTimeoutSeconds(int(DefaultTimeout / time.Second)),
		tls_client.WithClientProfile(prof),
		tls_client.WithCookieJar(jar),
	}
	// 代理优先级：显式配置（config.json / --proxy / channel_config）> 环境变量。
	//
	// 环境变量这条链是 W3-80 加的：面板（serve 进程）跑在 core 之外，
	// 它拿不到 channel_config（那是会话面才有的），只能靠 core 在 spawn 时
	// 以 HTTPS_PROXY 等环境变量下发代理——否则面板拉会话列表会直连超时，
	// 而同一个插件里对话却正常。插件自己配了 proxy 时仍优先用它。
	proxy := t.Proxy
	if proxy == "" {
		proxy = proxyFromEnv()
	}
	if proxy != "" {
		opts = append(opts, tls_client.WithProxyUrl(proxy))
	}
	if t.Insecure {
		opts = append(opts, tls_client.WithInsecureSkipVerify())
	}
	cli, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), opts...)
	if err != nil {
		return nil, NewErr(CUpstream, "初始化 TLS 客户端失败: %v", err)
	}
	// 流式专用：同配置但总超时为 0（见字段注释）。
	sopts := make([]tls_client.HttpClientOption, 0, len(opts))
	sopts = append(sopts, tls_client.WithTimeoutSeconds(0), tls_client.WithClientProfile(prof),
		tls_client.WithCookieJar(jar))
	if proxy != "" {
		sopts = append(sopts, tls_client.WithProxyUrl(proxy))
	}
	if t.Insecure {
		sopts = append(sopts, tls_client.WithInsecureSkipVerify())
	}
	scli, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), sopts...)
	if err != nil {
		return nil, NewErr(CUpstream, "初始化流式 TLS 客户端失败: %v", err)
	}
	t.cli, t.stream = cli, scli
	return t, nil
}

// Client 暴露底层客户端（上传 Azure Blob 时需要换绝对 URL、换头族）。
func (t *Transport) Client() tls_client.HttpClient { return t.cli }

// Close 释放连接。
func (t *Transport) Close() {
	if t.cli != nil {
		t.cli.CloseIdleConnections()
	}
	if t.stream != nil {
		t.stream.CloseIdleConnections()
	}
}

// header 构造请求头族（顺序也照真实网页来——顺序错也会被拒）。
func (t *Transport) header(extra map[string]string) fhttp.Header {
	h := fhttp.Header{
		"user-agent":      {t.UA},
		"accept":          {"*/*"},
		"accept-language": {"en,en-GB;q=0.9,en-US;q=0.8"},
		"cache-control":   {"no-cache"},
		"pragma":          {"no-cache"},
		"priority":        {"u=1, i"},
		"referer":         {t.Base + "/"},
		"sec-ch-ua":       {t.SecChUa},
		"sec-fetch-dest":  {"empty"},
		"sec-fetch-mode":  {"cors"},
		"sec-fetch-site":  {"same-origin"},
		"oai-device-id":   {t.DeviceID},
		"oai-did":         {t.DeviceID},
		"oai-language":    {"en-US"},
	}
	order := []string{"user-agent", "accept", "accept-language", "authorization", "cache-control",
		"chatgpt-account-id", "content-type", "oai-device-id", "oai-did", "oai-language"}

	if t.Identity == IdentityCodex {
		h["originator"] = []string{"Codex Browser"}
		h["x-openai-codex-window-type"] = []string{"browser"}
		h["x-openai-rate-limit-join-workspace"] = []string{"1"}
		h["x-openai-web-frontend"] = []string{"codex_webview"}
		h["sec-ch-ua-mobile"] = []string{"?0"}
		h["sec-ch-ua-platform"] = []string{`"Windows"`}
		order = append(order, "originator", "pragma", "priority",
			"sec-ch-ua", "sec-ch-ua-mobile", "sec-ch-ua-platform",
			"sec-fetch-dest", "sec-fetch-mode", "sec-fetch-site",
			"x-conduit-token", "x-oai-turn-trace-id",
			"x-openai-codex-window-type", "x-openai-rate-limit-join-workspace",
			"x-openai-web-frontend", "x-openai-web-sse-compression", "referer")
	} else {
		h["origin"] = []string{t.Base}
		h["sec-ch-ua-arch"] = []string{`"x86"`}
		h["sec-ch-ua-bitness"] = []string{`"64"`}
		h["sec-ch-ua-full-version"] = []string{`"146.0.0.0"`}
		h["sec-ch-ua-full-version-list"] = []string{`"Chromium";v="146.0.0.0", "Google Chrome";v="146.0.0.0", "Not/A)Brand";v="99.0.0.0"`}
		h["sec-ch-ua-mobile"] = []string{"?0"}
		h["sec-ch-ua-model"] = []string{`""`}
		h["sec-ch-ua-platform"] = []string{`"Windows"`}
		h["sec-ch-ua-platform-version"] = []string{`"19.0.0"`}
		h["oai-session-id"] = []string{t.SessionID}
		h["oai-client-version"] = []string{"prod-a194cd50d4416d3c0b47c740f206b12ce60f5887"}
		h["oai-client-build-number"] = []string{"6708908"}
		order = append(order, "origin", "pragma", "priority",
			"sec-ch-ua", "sec-ch-ua-arch", "sec-ch-ua-bitness", "sec-ch-ua-full-version",
			"sec-ch-ua-full-version-list", "sec-ch-ua-mobile", "sec-ch-ua-model",
			"sec-ch-ua-platform", "sec-ch-ua-platform-version",
			"sec-fetch-dest", "sec-fetch-mode", "sec-fetch-site",
			"oai-session-id", "oai-language", "oai-client-version", "oai-client-build-number",
			"x-conduit-token", "x-oai-turn-trace-id", "x-openai-web-sse-compression", "referer")
	}
	if t.AccessToken != "" {
		h["authorization"] = []string{"Bearer " + t.AccessToken}
	}
	if t.AccountID != "" {
		h["chatgpt-account-id"] = []string{t.AccountID}
	}
	for k, v := range extra {
		h[strings.ToLower(k)] = []string{v}
	}
	h[fhttp.HeaderOrderKey] = order
	h[fhttp.PHeaderOrderKey] = []string{":method", ":authority", ":scheme", ":path"}
	return h
}

// Do 发一个普通请求（非流式），返回状态码与完整 body（已解 gzip）。
func (t *Transport) Do(method, path string, body []byte, extra map[string]string) (int, []byte, error) {
	req, err := t.newReq(method, t.Base+path, body, extra)
	if err != nil {
		return 0, nil, err
	}
	resp, err := t.cli.Do(req)
	if err != nil {
		return 0, nil, NewErr(CUpstream, "%s %s 请求失败: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := readAllMaybeGzip(resp)
	if err != nil {
		return resp.StatusCode, nil, NewErr(CUpstream, "读响应失败: %v", err)
	}
	return resp.StatusCode, b, nil
}

// DoJSON 发请求并把响应解析成 map（非 2xx 也解析，交给上层分类）。
func (t *Transport) DoJSON(method, path string, body any, extra map[string]string) (int, map[string]any, []byte, error) {
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return 0, nil, nil, NewErr(CUsage, "请求体序列化失败: %v", err)
		}
		if extra == nil {
			extra = map[string]string{}
		}
		if _, ok := extra["content-type"]; !ok {
			extra["content-type"] = "application/json"
		}
	}
	st, b, err := t.Do(method, path, raw, extra)
	if err != nil {
		return st, nil, b, err
	}
	var m map[string]any
	if len(b) > 0 {
		_ = json.Unmarshal(b, &m)
	}
	return st, m, b, nil
}

// OpenStream 发起 SSE 请求，返回未关闭的响应（调用方负责 Close）。
//
// **用流式专用 client**（总超时 0）——长回答不能在 60s 处被 http.Client.Timeout 掐断
// （W3-74 实测 63.5s 触发 stream_truncated，整段正文作废）。空流兜底由调用方的
// idle 看门狗负责，不是这里。
func (t *Transport) OpenStream(path string, body []byte, extra map[string]string) (*fhttp.Response, error) {
	req, err := t.newReq("POST", t.Base+path, body, extra)
	if err != nil {
		return nil, err
	}
	cli := t.stream
	if cli == nil { // 未初始化流式 client（部分单测直接构造 Transport）⇒ 退回普通 client
		cli = t.cli
	}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, NewErr(CUpstream, "POST %s 请求失败: %v", path, err)
	}
	return resp, nil
}

func (t *Transport) newReq(method, url string, body []byte, extra map[string]string) (*fhttp.Request, error) {
	var rd io.Reader
	if body != nil {
		rd = strings.NewReader(string(body))
	}
	req, err := fhttp.NewRequest(method, url, rd)
	if err != nil {
		return nil, NewErr(CUsage, "构造请求失败: %v", err)
	}
	req.Header = t.header(extra)
	return req, nil
}

// ReadSSE 逐行读 SSE，把 `data: ` 后面的载荷交给 fn。
//
// 三点必须照做（否则会静默漏内容）：
//  1. `data: "v1"` 这类裸字符串帧会 JSON 解析失败，交给 fn 自己跳过；
//  2. `[DONE]` 是流结束标记，不是 JSON；
//  3. 上游可能 gzip 压缩（`x-openai-web-sse-compression: gzip`）。
func ReadSSE(resp *fhttp.Response, fn func(payload string) error) error {
	body := io.Reader(resp.Body)
	if strings.Contains(strings.ToLower(resp.Header.Get("content-encoding")), "gzip") {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return NewErr(CUpstream, "解 gzip 失败: %v", err)
		}
		defer gz.Close()
		body = gz
	}
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20) // 单帧上限 8MB（生图帧可能很大）
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if !strings.HasPrefix(line, "data:") {
			continue // 只关心 data 行（event: / id: / 空行忽略）
		}
		payload := strings.TrimPrefix(line, "data:")
		payload = strings.TrimPrefix(payload, " ")
		if payload == "" {
			continue
		}
		if err := fn(payload); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, ErrIdleTimeout) {
			return NewErr(CStreamTruncated, "读流中断: %v", ErrIdleTimeout)
		}
		return NewErr(CStreamTruncated, "读流中断: %v", err)
	}
	return nil
}

// OpenStreamIdle 与 OpenStream 相同，但给响应体包上**空闲看门狗**（W3-74）。
//
// 流式 client 无总超时（否则长回答会被 60s 掐断），所以必须由它提供「卡死就放弃」。
// 超时后关闭响应体，阻塞中的 Read 会立刻返回，ReadSSE 将其归 stream_truncated。
func (t *Transport) OpenStreamIdle(path string, body []byte, extra map[string]string, idle time.Duration) (*fhttp.Response, error) {
	resp, err := t.OpenStream(path, body, extra)
	if err != nil {
		return nil, err
	}
	resp.Body = newIdleWatcher(resp.Body, idle)
	return resp, nil
}

// readAllMaybeGzip 读全部 body；若响应声明 gzip 则解压（tls-client 通常已解，这里兜底）。
func readAllMaybeGzip(resp *fhttp.Response) ([]byte, error) {
	if strings.Contains(strings.ToLower(resp.Header.Get("content-encoding")), "gzip") {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return io.ReadAll(resp.Body) // 声明了但没真压，直接读
		}
		defer gz.Close()
		return io.ReadAll(gz)
	}
	return io.ReadAll(resp.Body)
}

// StatusError 把非 2xx 响应翻成内核错误（分类见 event.go 的 KindAndScope）。
func StatusError(method, path string, status int, body []byte) *Error {
	e := &Error{Code: CUpstream, HTTPStatus: status,
		Message: fmt.Sprintf("%s %s 返回 HTTP %d", method, path, status),
		Detail:  trunc(string(body), 600)}
	// 上游错误体有两种形状：{"detail":"..."} 与 {"detail":{"message","code"}}
	var m map[string]any
	if json.Unmarshal(body, &m) == nil {
		switch d := m["detail"].(type) {
		case string:
			e.Message += ": " + d
			if strings.Contains(strings.ToLower(d), "unusual activity") {
				e.ErrCode = "unusual_activity"
				e.Code = CTransient
			} else if strings.Contains(strings.ToLower(d), "model not found") {
				// 伪装 404：多半是 sentinel 质量不足，不是模型不存在
				e.ErrCode = "model_not_found_disguised"
			}
		case map[string]any:
			if msg, ok := d["message"].(string); ok {
				e.Message += ": " + msg
			}
			if code, ok := d["code"].(string); ok {
				e.ErrCode = code
				if code == "input_too_large" || code == "message_length_exceeds_limit" {
					e.Code = CUsage
				}
			}
		}
		if errObj, ok := m["error"].(map[string]any); ok {
			if code, ok := errObj["code"].(string); ok && e.ErrCode == "" {
				e.ErrCode = code
			}
		}
	}
	if status == 429 {
		e.Code = CRateLimited
	}
	return e
}

// proxyFromEnv 读环境变量里的代理（大写优先，与 net/http 的惯例一致）。
//
// 为什么需要（W3-80）：面板（serve 进程）由 gateway 拉起，只拿得到 --data/--listen，
// 拿不到 core 的代理配置（那是 channel_config 才有的东西，父请求才有）。
// core 于是以 HTTPS_PROXY 形式在 spawn 时下发代理，这里把它接进来——
// 否则面板拉会话列表会直连上游超时，而同插件的对话却是好的（容易被误判成“面板坏了”）。
func proxyFromEnv() string {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}
