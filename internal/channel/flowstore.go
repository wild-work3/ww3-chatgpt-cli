package channel

// flowstore —— 登录流程的持久化（<data>/auths/flows/<id>.json）。
//
// chatgpt 的 form 范式是同步的（begin → finish 一步落盘凭据），没有跨进程等回调的需求，
// 但插件是**一请求一进程**（W3-20：core 的 auth.begin / auth.finish / auth.status 各自
// spawn 一个 `call` 进程）。若把 flow 放进程内存 map，finish 进程必然看不到 begin 进程
// 创建的 flow，`auth.finish` 会返回 not_found，登录永远失败。
//
// 所以 flow 必须落盘（W3-20「登录 flow 必须落盘」）。安全铁律同 glm 的 ww3login.go：
// 文件里**绝不写 token**——只存 method/state/hint/error/account 事实，凭据本身在
// auth.finish 验活通过后由调用方 cgpt.SaveCred 写进 <data>/auths/<name>.json（W3-73：先验活后落盘）。
//
// flow id 用 cgpt.NewUUID()（v4 UUID，纯 hex + '-'，文件安全，无需 sanitize）。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	"github.com/wild-work3/ww3-protocol/authflow"
)

// flowTTL 流程有效期（与 core 的 30 分钟清理窗口一致）。
const flowTTL = 30 * time.Minute

// loginFlow 一次登录流程（chatgpt 的 form / none 两种范式）。
// 首次创建即落盘；后续 status/finish/cancel 从磁盘加载同一份。
type loginFlow struct {
	ID        string            `json:"id"`
	Method    string            `json:"method"`
	State     authflow.State    `json:"state"`
	Hint      string            `json:"hint,omitempty"`
	Error     *authflow.Error   `json:"error,omitempty"`
	Account   *authflow.Account `json:"account,omitempty"`
	CreatedAt int64             `json:"created_at"`
	ExpiresAt int64             `json:"expires_at"`
}

// flowStore 落盘的登录流程表。
type flowStore struct{ dir string }

func newFlowStore(dataDir string) *flowStore {
	return &flowStore{dir: filepath.Join(dataDir, "auths", "flows")}
}

func (s *flowStore) path(id string) string { return filepath.Join(s.dir, id+".json") }

// create 新建流程并首次落盘（失败则登录流程不可用，必须报错）。
func (s *flowStore) create(method string) (*loginFlow, error) {
	now := time.Now()
	f := &loginFlow{ID: cgpt.NewUUID(), Method: method, State: authflow.StateWaitingInput,
		CreatedAt: now.Unix(), ExpiresAt: now.Add(flowTTL).Unix()}
	return f, s.save(f)
}

// save 原子写（tmp + rename，0600）。
func (s *flowStore) save(f *loginFlow) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path(f.ID) + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path(f.ID))
}

// load 从磁盘加载流程；超时置 expired（不阻塞，save 失败只留内存态）。
func (s *flowStore) load(id string) (*loginFlow, bool) {
	b, err := os.ReadFile(s.path(id))
	if err != nil {
		return nil, false
	}
	f := &loginFlow{}
	if json.Unmarshal(b, f) != nil {
		return nil, false
	}
	if !f.State.Terminal() && time.Now().Unix() > f.ExpiresAt {
		f.State = authflow.StateExpired
		_ = s.save(f)
	}
	return f, true
}