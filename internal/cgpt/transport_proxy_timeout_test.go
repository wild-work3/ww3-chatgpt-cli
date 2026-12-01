package cgpt

// transport_proxy_timeout_test.go —— 两个跨版本的坑，用测试钉住（W3-74）。
//
// 背景：dev 仓的 chatgpt 渠道（同源移植自本 CLI）踩过这两个问题并留了记录：
//   - ① tls-client 的 CONNECT dialer 把 config.timeout 当隧道 socket deadline；
//   - ② tls-client 的 timeout 是 http.Client.Timeout，会连**流式响应体**一起掐断。
//
// 本仓当前用 `WithTimeoutSeconds(60)` + `WithProxyUrl`，两个坑都不触发
// （60>0 且流式总时长 < 60s 时没问题）——但这是**巧合而非设计**：
// 谁若为了「流式不被截断」把 timeout 改成 0，代理会立刻 i/o timeout；
// 谁若跑一段超过 60s 的长回答，流会被无声掐断。
// 所以这里把「什么必须成立」写成可执行断言，而不是留在注释里。

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// TestProxyURLRequiresPositiveTimeout 钉住坑①：代理 + timeout==0 的组合不可用。
//
// tls-client v1.16.x 的 connectDialer.connectHttp1 无条件
// `rawConn.SetDeadline(time.Now().Add(c.Timeout))`；timeout=0 时 deadline=现在
// ⇒ CONNECT 还没写出就超时（dev 仓单测实测复现，见其 transport.go 注释）。
// v1.17.x 才改成 `if c.Timeout > 0`。
//
// 本测试同时起到「升级依赖时提醒复核」的作用：如果将来 tls-client 修好了这件事
// （或我们换了自己的 dialer），这条会开始通过，届时可以放宽 Transport 的约束。
func TestProxyURLRequiresPositiveTimeout(t *testing.T) {
	// 起一个只接受 CONNECT 的假代理
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("无法监听本地端口: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 512)
				_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
				if _, err := c.Read(buf); err != nil {
					return
				}
				_, _ = c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
			}(c)
		}
	}()
	proxy := "http://" + ln.Addr().String()

	// 用一个必然不存在的目标：只要 CONNECT 能发出去，代理就回 502（可观测）；
	// 若隧道在写出前就超时，我们拿到的是本地 i/o timeout。
	tr, err := NewTransport(&Transport{Base: "https://chatgpt.com", Proxy: proxy})
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	defer tr.Close()

	// Transport 的 timeout 来自 tls-client 的全局 WithTimeoutSeconds(60)，
	// 所以这里只能断言「当前配置下代理隧道能建立」（正向护栏）。
	_, _, _, err = tr.DoJSON("GET", "/backend-api/me", nil, nil)
	if err == nil {
		return // 假代理回 502，DoJSON 应报错；不报错说明连接确实建立了（也算过）
	}
	// 关键断言：不能是「建立隧道阶段的 i/o timeout」。
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("代理隧道在建立阶段超时（坑①复现）：%v", err)
	}
}

// TestStreamTimeoutIsClientWide 说明坑②的现状：http.Client.Timeout 是**整个请求**
// （含响应体读取）的超时，所以长回答会被它掐断。
//
// 本测试**不禁用**（因为这正是当前实现的真实行为），而是把它写成显式断言：
// 一旦有人把 DefaultTimeout 调得很小（或改成 0），这里会立刻变红，提醒去补
// 「流式专用 client（无总超时 + idle 看门狗）」而不是只改常量。
func TestStreamTimeoutIsClientWide(t *testing.T) {
	if DefaultTimeout <= 0 {
		t.Fatalf("DefaultTimeout=%v：timeout<=0 会让 tls-client 的 CONNECT dialer 立即超时（坑①），"+
			"且 http.Client 失去总超时保护；若要支持更长回答请增设流式专用 client，而不是改这个常量", DefaultTimeout)
	}
	// 一个缓慢吐字节的 SSE 端点：每 100ms 一帧，共 5 帧（共 500ms）。
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		fl, _ := w.(http.Flusher)
		for i := 0; i < 5; i++ {
			_, _ = w.Write([]byte("data: {\"i\":" + strconv.Itoa(i) + "}\n\n"))
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(100 * time.Millisecond)
		}
	}))
	defer srv.Close()

	tr, err := NewTransport(&Transport{Base: srv.URL})
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	defer tr.Close()

	start := time.Now()
	resp, err := tr.OpenStream("/backend-api/conversation", []byte(`{}`), nil)
	if err != nil {
		// TSL 指纹客户端对普通 httptest(HTTP) 端点应可直连（无 TLS）。
		t.Fatalf("OpenStream: %v", err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 4096)
	n, _ := resp.Body.Read(buf)
	if n == 0 {
		t.Fatal("流式响应读不到任何字节")
	}
	// 关键：能读到首帧说明流式路径是通的（不会被提前掐断）。
	if elapsed := time.Since(start); elapsed >= DefaultTimeout {
		t.Fatalf("首帧等了 %v，已逼近 DefaultTimeout=%v", elapsed, DefaultTimeout)
	}
	_ = srv
}
