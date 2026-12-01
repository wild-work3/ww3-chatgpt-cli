package cgpt

// idle.go —— 流式读取的空闲看门狗（W3-74）。
//
// 为什么必须有它：流式 client 的 `http.Client.Timeout` 已设为 0（否则长回答会在 60s
// 处被掐断，实测见 transport.go 的 client 字段注释）。但「无总超时」不等于「可以无限
// 等」——上游卡死（TCP 半开、网关不吐字节也不关连接）时必须能放弃，否则插件进程会一直
// 挂着直到 core 的 ChatTimeout（300s）才被杀，期间白占并发配额。
//
// 实现要点：拿不到底层 net.Conn（tls-client 封装在 RoundTripper 里），所以用
// **「空闲超时 ⇒ Close 响应体」** 这条等价路径——net/http 的 Body.Close 会让正在阻塞的
// Read 立刻返回错误，这正是 http.Server 处理超时连接的标准做法。
//
// 语义与旧版 dev/internal/idle 一致：**只看「两次成功读取之间的间隔」**，不限制总时长。
// 慢但持续的流（每 30s 一帧）应当继续，卡死的流（几分钟零字节）必须断。

import (
	"errors"
	"io"
	"sync"
	"time"
)

// ErrIdleTimeout 是空闲看门狗触发的错误（调用方据此归 stream_truncated）。
var ErrIdleTimeout = errors.New("chatgpt: 上游 SSE 空闲超时（长时间无新帧）")

// DefaultIdleTimeout 是两次读取之间允许的最长间隔。
//
// 取值依据：上游首字慢（sentinel 五步 + 模型排队 + 联网搜索）时，首帧前常有 10~30s
// 静默；取 90s 既不误杀慢启动，也能在真卡死时比 core 的 300s 早 3 倍放弃。
const DefaultIdleTimeout = 90 * time.Second

// idleWatcher 是「每次成功读取当作心跳」的看门狗。
//
// 用法：包在响应体上；超时未读到任何字节就 Close 底层 body，让阻塞中的 Read 返回错误。
type idleWatcher struct {
	src     io.ReadCloser
	closer  func() error // 超时时的打断动作（通常是 src.Close）
	d       time.Duration
	mu      sync.Mutex
	timer   *time.Timer
	fired   atomicBool
	stopped bool
}

// atomicBool 是最小的 bool 包装（避免为一行判断引 sync/atomic 的泛型）。
type atomicBool struct {
	mu sync.Mutex
	v  bool
}

func (b *atomicBool) set(v bool) { b.mu.Lock(); b.v = v; b.mu.Unlock() }
func (b *atomicBool) get() bool  { b.mu.Lock(); defer b.mu.Unlock(); return b.v }

// newIdleWatcher 构造看门狗并开始计时。d<=0 时用 DefaultIdleTimeout。
func newIdleWatcher(src io.ReadCloser, d time.Duration) *idleWatcher {
	if d <= 0 {
		d = DefaultIdleTimeout
	}
	w := &idleWatcher{src: src, closer: src.Close, d: d}
	w.arm()
	return w
}

// arm 重新计时。注意：这里**不**在 Read 期间停表——大帧的解析耗时也算「有进展」，
// 而真正的卡死是「Read 阻塞住不动」，两者由 Read 是否返回来区分。
func (w *idleWatcher) arm() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	if w.timer != nil {
		w.timer.Stop()
	}
	w.timer = time.AfterFunc(w.d, func() {
		w.fired.set(true)
		_ = w.closer() // 打断阻塞中的 Read（net/http: Body.Close 让 Read 立即返回）
	})
}

// Read 实现 io.Reader：读到字节就重置计时。
func (w *idleWatcher) Read(p []byte) (int, error) {
	if w.fired.get() {
		return 0, ErrIdleTimeout
	}
	n, err := w.src.Read(p)
	if w.fired.get() {
		// 超时已经发生：即使这次拿到数据也按超时处理（内容不完整，不能当正常流）
		return n, ErrIdleTimeout
	}
	if n > 0 {
		w.arm()
	}
	return n, err
}

// Close 停表并关闭底层响应体。
func (w *idleWatcher) Close() error {
	w.mu.Lock()
	w.stopped = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.mu.Unlock()
	return w.src.Close()
}
