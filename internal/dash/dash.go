// Package dash 是 chatgpt-cli 的 dashboard 插槽（ui.main）：只读的会话管理面板。
//
// 它是 ww3 插槽包装层的附加式实现——不改动 chatgpt-cli 原有 CLI 命令，只在插件
// manifest 上声明 ui.main 并提供一个 `serve` 命令，把 internal/cgpt 内核里已有的
// 会话管理能力（ConvListAll / ConvGet / ConvHistory）以只读方式暴露成 Web 面板：
//
//	列表 → 单会话历史 → 导出 markdown
//
// 首版刻意**不做任何写操作**（改名/删除/停止都不出现在面板里），把破坏性能力留给
// 后续的 tools[]（W3-67 只留 rpc 形态）去承接。匿名通道（无凭据）下会话列表不可用，
// 返回明确的 403（匿名对话不落账号历史），而不是伪装成空列表。
package dash

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"strings"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	"github.com/pyichiban/chatgpt-cli/internal/channel"
)

//go:embed web
var webFS embed.FS

// Handler 构造 dashboard 的 HTTP 路由。
//
// 路由表：
//	GET /healthz             → 探活（gateway webproc 用）
//	GET /                    → index.html 及静态资源（文档内相对路径）
//	GET /api/convs           → 会话列表（只读）
//	GET /api/convs/{id}      → 单会话历史（按轮归并，只读）
func Handler(ch *channel.Channel) http.Handler {
	h := &dashHandler{ch: ch}
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	mux.Handle("/", http.FileServer(http.FS(sub)))
	mux.HandleFunc("/healthz", h.health)
	mux.HandleFunc("/api/convs", h.listConvs)
	mux.HandleFunc("/api/convs/", h.convDetail)
	return mux
}

type dashHandler struct{ ch *channel.Channel }

// client 每次请求构造一个内核客户端（低频 UI，用后即弃，凭据按 ch 的既有优先级选）。
func (h *dashHandler) client(r *http.Request) (*cgpt.Client, error) {
	return h.ch.Client(r.Context(), "", nil)
}

func (h *dashHandler) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

// listConvs 返回会话列表（内部翻页取全量）。
func (h *dashHandler) listConvs(w http.ResponseWriter, r *http.Request) {
	c, err := h.client(r)
	if err != nil {
		jsonErr(w, http.StatusBadGateway, "打开客户端失败: "+err.Error())
		return
	}
	defer c.Close()
	if c.Anon() {
		jsonErr(w, http.StatusForbidden, "匿名通道没有会话列表（匿名对话不落账号历史）")
		return
	}
	list, err := c.T.ConvListAll("updated")
	if err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}
	// ConvListAll 出错时也可能带回部分数据（翻到一半断），如实回传
	jsonOK(w, map[string]any{"convs": list, "total": len(list)})
}

// convDetail 返回单会话历史（只读，按轮归并）。
func (h *dashHandler) convDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/convs/")
	if id == "" || strings.Contains(id, "/") {
		jsonErr(w, http.StatusNotFound, "会话 ID 缺失或非法")
		return
	}
	c, err := h.client(r)
	if err != nil {
		jsonErr(w, http.StatusBadGateway, "打开客户端失败: "+err.Error())
		return
	}
	defer c.Close()
	if c.Anon() {
		jsonErr(w, http.StatusForbidden, "匿名通道没有会话历史（匿名对话不落账号历史）")
		return
	}
	numTurns := 50
	if v := r.URL.Query().Get("turns"); v != "" {
		if n := atoi(v); n > 0 {
			numTurns = n
		}
	}
	d, err := c.T.ConvGet(id, numTurns)
	if err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}
	turns := cgpt.ConvHistory(d)
	jsonOK(w, map[string]any{
		"conversation_id": d.ID,
		"title":           d.Title,
		"count":           len(turns),
		"turns":           turns,
	})
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func jsonOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}