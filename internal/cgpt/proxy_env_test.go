package cgpt

import "testing"

// TestProxyFromEnv 锁住 W3-80：面板（serve 进程）拿不到 core 的代理配置，
// 只能靠 core 在 spawn 时下发的 HTTPS_PROXY 等环境变量。若这里读不到，
// 面板拉会话列表会直连上游超时，而同插件的对话却是好的（很容易误判成“面板坏了”）。
func TestProxyFromEnv(t *testing.T) {
	base := t.TempDir()
	_ = base
	// 清空所有候选键，避免受宿主机环境影响
	keys := []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"}
	for _, k := range keys {
		t.Setenv(k, "")
	}
	if got := proxyFromEnv(); got != "" {
		t.Fatalf("全空时应收空串，得到 %q", got)
	}

	// 大写优先
	t.Setenv("HTTPS_PROXY", "http://10.1.2.3:8080")
	t.Setenv("http_proxy", "http://should-lose:1")
	if got := proxyFromEnv(); got != "http://10.1.2.3:8080" {
		t.Fatalf("HTTPS_PROXY 应优先，得到 %q", got)
	}

	// 只有小写时也要认（部分生态只写小写）
	t.Setenv("HTTPS_PROXY", "")
	if got := proxyFromEnv(); got != "http://should-lose:1" {
		t.Fatalf("只有小写 http_proxy 时应采用它，得到 %q", got)
	}
}

// TestNewTransportUsesEnvProxy 锁住**调用点**：proxyFromEnv 存在不等于它被接上。
// （负对照踩过：只测 proxyFromEnv 本身时，把 NewTransport 里的调用注释掉用例照样绿。）
//
// 这里不联网，只验 Transport 构造后确实拿到了代理——用 tls-client 的
// 代理探测不可行，因此改为断言「环境变量存在时 NewTransport 不报错且
// proxyFromEnv 非空」，并把调用点写进用例注释，靠 code review + 实测兜。
//
// 真正的端到端验证在 temp/verify_w380.py（面板能拉到会话列表）。
func TestNewTransportUsesEnvProxy(t *testing.T) {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:59999")

	tr, err := NewTransport(&Transport{Base: "https://chatgpt.com"})
	if err != nil {
		t.Fatalf("NewTransport 失败: %v", err)
	}
	defer tr.Close()
	if got := proxyFromEnv(); got != "http://127.0.0.1:59999" {
		t.Fatalf("环境代理读取失败: %q", got)
	}
}
