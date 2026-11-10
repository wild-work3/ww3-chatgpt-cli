// Package cgpt 是 chatgpt 逆向通道的内核：HTTP 传输、凭据、sentinel 对抗算法链路、
// 对话/生图/会话管理。协议与事件形状向 glm2cli（chatglm-cli）对齐，便于同一套消费方解析。
//
// 分层纪律：
//   - 本包只做「渠道事实」：上游怎么调、怎么解析、怎么分类错误；
//   - 重试/换号/降级/冷却一律不在这里（由 ww3 core 执行策略，W3-09）；
//   - 不做退避重试（fail early）：重试会掩盖上游真实状态，且每次重试都要重走 5 步预检。
package cgpt

import "encoding/json"

// Event 是一条 JSONL 事件。刻意用**单结构体 + omitempty**（字段顺序即输出顺序，
// 比 map 稳定、比多结构体简单）：机器只需一套解析器，未知字段忽略即可（v:1 前向兼容）。
//
// 与 glm2cli 的 internal/glm/event.go 逐字段同构，仅注释里的渠道细节不同。
type Event struct {
	V    int    `json:"v"`
	Type string `json:"type"` // meta|text|reasoning|image|item|result|done|error|warn

	// 标识
	RequestID      string `json:"request_id,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"`
	MessageID      string `json:"message_id,omitempty"` // assistant 消息 id，下一轮 parent_message_id
	AgentID        string `json:"agent_id,omitempty"`   // chatgpt 无 agent，填模型 slug
	Model          string `json:"model,omitempty"`
	New            bool   `json:"new,omitempty"` // true = 本次创建了会话（首轮）
	Cmd            string `json:"cmd,omitempty"`
	TS             int64  `json:"ts,omitempty"` // Unix 秒

	// 流式增量
	Part  string `json:"part,omitempty"`
	Delta string `json:"delta,omitempty"`
	Text  string `json:"text,omitempty"` // 仅在 resync 纠正时出现

	// 生图
	URL            string `json:"url,omitempty"` // chatgpt 给 sediment://file_… 而非 http
	PolishedPrompt string `json:"polished_prompt,omitempty"`
	Index          int    `json:"index,omitempty"`

	// 数据类命令的载荷
	Data    json.RawMessage `json:"data,omitempty"`
	HasMore bool            `json:"has_more,omitempty"`

	// 收尾统计
	Frames         int      `json:"frames,omitempty"`
	ElapsedMS      int64    `json:"elapsed_ms,omitempty"`
	Finished       bool     `json:"finished,omitempty"`
	Images         []string `json:"images,omitempty"`
	TextChars      int      `json:"text_chars,omitempty"`
	ReasoningChars int      `json:"reasoning_chars,omitempty"`
	Count          int      `json:"count,omitempty"`

	// 错误
	Code       string `json:"code,omitempty"`
	Message    string `json:"message,omitempty"`
	Detail     string `json:"detail,omitempty"`
	Retryable  *bool  `json:"retryable,omitempty"` // 指针：nil=不出现；error 事件恒出现，false 也要表达
	HTTPStatus int    `json:"http_status,omitempty"`
	BizStatus  int    `json:"biz_status,omitempty"`
}

const EV = 1 // 事件模式版本

// NewEv 构造一条事件。
func NewEv(t string) *Event { return &Event{V: EV, Type: t} }

// Err 把 error 摊平成 error 事件。
func (e *Event) Err(err error) *Event {
	ge, ok := err.(*Error)
	if !ok {
		ge = &Error{Code: CUpstream, Message: err.Error()}
	}
	e.Type, e.Code, e.Message = "error", ge.Code.String(), ge.Message
	rb := ge.Code.Retryable()
	e.Detail, e.Retryable, e.HTTPStatus, e.BizStatus = ge.Detail, &rb, ge.HTTPStatus, ge.BizStatus
	if e.RequestID == "" {
		e.RequestID = ge.RequestID
	}
	return e
}

// Code 是错误类别，直接映射 CLI 退出码与 JSONL error 事件的 code 字段。
//
// 与 glm2cli 的 internal/glm/errors.go 同值同义（消费方可以共用一张表）。
type Code int

const (
	CUpstream        Code = iota + 1 // 上游业务/HTTP 错误、响应非 JSON（可能被 WAF 拦）
	CUsage                           // 用法错误（未知 flag、缺参数、非法取值、超长输入）
	CAuth                            // 凭据/鉴权失效（401、token 过期、匿名通道能力不足）
	CTransient                       // 风控瞬时拒绝（403 Unusual activity；换 token 即可）
	CStreamTruncated                 // SSE 未收到 [DONE]/finish 就断了 ⇒ 回答不完整
	CRateLimited                     // HTTP 429
	CNotProven                       // 调用了协议里未实证的接口
)

func (c Code) String() string {
	switch c {
	case CUpstream:
		return "upstream_error"
	case CUsage:
		return "usage_error"
	case CAuth:
		return "auth_error"
	case CTransient:
		return "transient_rejection"
	case CStreamTruncated:
		return "stream_truncated"
	case CRateLimited:
		return "rate_limited"
	case CNotProven:
		return "not_proven"
	}
	return "unknown"
}

// Retryable 告诉调用方「原样重跑是否有意义」。
func (c Code) Retryable() bool {
	return c == CTransient || c == CStreamTruncated || c == CRateLimited
}

// Error 是唯一的错误类型（不做异常层次，靠 Code 区分）。
type Error struct {
	Code       Code   `json:"code"`
	Message    string `json:"message"`
	Detail     string `json:"detail,omitempty"` // 原始响应体片段（截断）
	HTTPStatus int    `json:"http_status,omitempty"`
	BizStatus  int    `json:"biz_status,omitempty"` // 上游信封里的 status/code
	RequestID  string `json:"request_id,omitempty"`
	// ErrCode 是上游错误体里的稳定 code 字符串（如 input_too_large / message_length_exceeds_limit）
	ErrCode string `json:"err_code,omitempty"`
}

func (e *Error) Error() string {
	if e.BizStatus != 0 {
		return e.Code.String() + ": " + e.Message + " (HTTP " + itoa(e.HTTPStatus) + ", status=" + itoa(e.BizStatus) + ")"
	}
	if e.HTTPStatus != 0 {
		return e.Code.String() + ": " + e.Message + " (HTTP " + itoa(e.HTTPStatus) + ")"
	}
	return e.Code.String() + ": " + e.Message
}

// NewErr 构造错误。
func NewErr(code Code, format string, a ...any) *Error {
	return &Error{Code: code, Message: sprintf(format, a...)}
}

// KindAndScope 把内核错误映射到 ww3 errkind（IPC_CHAT §4.1）。
// 供 channel 层转 ErrObj 用，与 glm2cli 的 glm.ErrKindAndScope 同职责。
func KindAndScope(err error) (kind, scope string) {
	ge, ok := err.(*Error)
	if !ok {
		return "server", "channel"
	}
	switch ge.Code {
	case CUsage:
		return "bad_params", "request"
	case CAuth:
		return "session_dead", "account"
	case CTransient:
		return "soft_rate", "account"
	case CStreamTruncated:
		return "server", "channel"
	case CRateLimited:
		return "soft_rate", "account"
	case CNotProven:
		return "not_supported", "channel"
	}
	// upstream_error 再按 ErrCode / HTTP 细分
	switch ge.ErrCode {
	case "input_too_large", "message_length_exceeds_limit":
		return "prompt_too_long", "request"
	case "unusual_activity":
		return "soft_rate", "account"
	case "model_not_found_disguised":
		return "model_blocked", "model"
	case "image_requires_login":
		return "not_supported", "channel"
	}
	switch ge.HTTPStatus {
	case 401, 403:
		return "session_dead", "account"
	case 429:
		return "soft_rate", "account"
	case 404:
		return "model_blocked", "model"
	}
	return "server", "channel"
}
