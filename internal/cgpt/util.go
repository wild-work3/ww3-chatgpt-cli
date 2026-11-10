package cgpt

// 小工具（避免为 itoa/sprintf 各引一次 fmt/strconv 到每个文件）。

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

var b64URL = base64.URLEncoding

func itoa(i int) string { return strconv.Itoa(i) }

func sprintf(format string, a ...any) string { return fmt.Sprintf(format, a...) }

// trunc 截断长串用于错误体/日志（避免把 90KB 的 dx 或整页 HTML 打进错误消息）。
func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func boolPtr(b bool) *bool { return &b }

// firstNonEmpty 返回第一个非空串。
func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// base64URLDecode 解 base64url（供 JWT 解析用，避免每处都 import encoding/base64）。
func base64URLDecode(s string) ([]byte, error) { return b64URL.DecodeString(s) }

// HTTPGet 简单 GET（下载参考图用，不走 chatgpt 头族）。
func HTTPGet(u string) ([]byte, error) { return httpGet(u) }

// httpGet 简单 GET（下载参考图用，不走 chatgpt 头族）。
func httpGet(u string) ([]byte, error) {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("user-agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/151.0.0.0 Safari/537.36")
	resp, err := httpCli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
}

var httpCli = &http.Client{Timeout: 120 * time.Second}
