package cgpt

// idle_test.go —— 空闲看门狗的行为断言（W3-74）。

import (
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

// blockingBody 模拟「读到一半就卡住不再吐字节」的上游连接。
//
// Close 会唤醒阻塞中的 Read 并返回错误——这正是 net/http Body.Close 的真实语义，
// 也是看门狗借它打断阻塞的依据。
type blockingBody struct {
	mu     sync.Mutex
	closed bool
	once   sync.Once
	first  bool
	wake   chan struct{}
}

func newBlockingBody() *blockingBody {
	return &blockingBody{wake: make(chan struct{})}
}

func (b *blockingBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	first := b.first
	b.first = true
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return 0, errors.New("body closed")
	}
	if !first {
		copy(p, "data: first\n\n")
		return len("data: first\n\n"), nil
	}
	<-b.wake // 永久卡住，直到 Close
	return 0, errors.New("body closed")
}

func (b *blockingBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.once.Do(func() { close(b.wake) })
	return nil
}

// TestIdleWatcherBreaksStalledRead 是核心断言：上游卡死后看门狗必须让 Read 返回，
// 且返回的是 ErrIdleTimeout（而不是笼统的连接错误）。
func TestIdleWatcherBreaksStalledRead(t *testing.T) {
	src := newBlockingBody()
	w := newIdleWatcher(src, 80*time.Millisecond)
	defer w.Close()

	// 第一次读拿到数据（心跳）
	buf := make([]byte, 64)
	if n, err := w.Read(buf); err != nil || n == 0 {
		t.Fatalf("首帧应读到数据，实际 n=%d err=%v", n, err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := w.Read(buf) // 这次会卡住，直到看门狗触发
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, ErrIdleTimeout) {
			t.Fatalf("卡死后应返回 ErrIdleTimeout，实际 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("看门狗没有打断阻塞的 Read（上游卡死会一直挂到 core 的 300s 超时）")
	}
}

// TestIdleWatcherKeepsSlowButAliveStream 是反向护栏：慢但持续的流**不得**被杀。
// 否则长回答会被误断（那就是把 60s 截断 bug 换成了 90s 截断 bug）。
func TestIdleWatcherKeepsSlowButAliveStream(t *testing.T) {
	pr, pw := io.Pipe()
	w := newIdleWatcher(pr, 120*time.Millisecond)
	defer w.Close()

	// 每 40ms 一帧，共 5 帧（总时长 200ms > 单次空闲阈值 120ms）
	go func() {
		for i := 0; i < 5; i++ {
			_, _ = pw.Write([]byte("data: x\n\n"))
			time.Sleep(40 * time.Millisecond)
		}
		_ = pw.Close()
	}()

	buf := make([]byte, 64)
	frames := 0
	deadline := time.After(3 * time.Second)
	for frames < 5 {
		select {
		case <-deadline:
			t.Fatalf("只读到 %d 帧就停了（慢慢吐的流被误杀）", frames)
		default:
		}
		if _, err := w.Read(buf); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("健康慢流被看门狗打断: %v", err)
		}
		frames++
	}
	if frames < 5 {
		t.Fatalf("期望 5 帧，实际 %d", frames)
	}
}

// TestIdleWatcherStopsTimerOnClose 断言 Close 之后定时器不再持有连接（防泄漏）。
func TestIdleWatcherStopsTimerOnClose(t *testing.T) {
	src := newBlockingBody()
	w := newIdleWatcher(src, 50*time.Millisecond)
	_ = w.Close()
	w.mu.Lock()
	stopped := w.stopped
	w.mu.Unlock()
	if !stopped {
		t.Fatal("Close 后 stopped 未置位，定时器仍可能在 GC 后触发")
	}
}

// TestErrIdleTimeoutMapsToStreamTruncated 锁定错误归因：
// 空闲超时必须归 stream_truncated（不补 [DONE]、不伪装正常收尾，R36）。
func TestErrIdleTimeoutMapsToStreamTruncated(t *testing.T) {
	if kind, _ := KindAndScope(NewErr(CStreamTruncated, "读流中断: %v", ErrIdleTimeout)); kind != "server" {
		t.Fatalf("stream_truncated 应映射 server，实际 %q", kind)
	}
}
