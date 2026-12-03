// Package dash 是 chatgpt-cli 的 dashboard 插槽（ui.main）：**本渠道的聚合面板**。
//
// 定位（W3-79）：主面板标签叫渠道名「ChatGPT」，不是「会话管理」——
// 它是「该渠道的配置 + 额外功能」的聚合页，会话管理只是当前先提供的那一块，
// 以后会在这里继续加渠道配置/诊断/额度等功能。标题写成子功能名会让以后加功能时无处安放。
//
// 实现方式：不改动 chatgpt-cli 原有 CLI 命令，只在插件 manifest 上声明 ui.main
// 并提供一个 `serve` 命令，把 internal/cgpt 内核里已有的会话管理能力
// （ConvListAll / ConvGet / ConvHistory）以只读方式暴露成 Web 面板：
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

// convPageSize 是面板会话列表的默认页大小（W3-84）。
//
// 20 与上游端点默认值一致：一次请求就能拿到，不需要客户端指定 limit。
const convPageSize = 20

// Handler 构造 dashboard 的 HTTP 路由。
//
// 路由表：
//	GET /healthz             → 探活（gateway webproc 用）
//	GET /                    → index.html 及静态资源（文档内相对路径）
//	GET /api/accounts        → 账号列表（面板的账号切换下拉框数据源）
//	GET /api/convs           → 会话列表（只读，**单页**；`?auth=` 比账号、`?offset=&limit=` 翻页）
//	GET /api/convs/{id}      → 单会话历史（按轮归并，只读；同样支持 `?auth=`）
//
// **账号隔离是必要的**（W3-80）：会话列表与历史是**账号级**数据，不同账号看到的是
// 各自上游的会话。早前这两个端点不接受 auth 参数、固定用“默认凭据”，结果在
// 未在渠道配置里钉 `auth` 时恒为匿名 → 面板一直报「匿名通道没有会话列表」403，
// 而对话却是好用的（它走 core 下发的 account_uid）。现改为面板显式传账号。
func Handler(ch *channel.Channel) http.Handler {
	h := &dashHandler{ch: ch}
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	mux.Handle("/", http.FileServer(http.FS(sub)))
	mux.HandleFunc("/healthz", h.health)
	mux.HandleFunc("/api/accounts", h.listAccounts)
	mux.HandleFunc("/api/convs", h.listConvs)
	mux.HandleFunc("/api/convs/", h.convDetail)
	return mux
}

type dashHandler struct{ ch *channel.Channel }

// client 每次请求构造一个内核客户端（低频 UI，用后即弃）。
//
// auth 为面板选定的凭据名（即 core 侧的 RemoteUID / auths 下的文件名，不含 .json）；
// 空串时退回插件自身的既有优先级（渠道配置 auth → 第一条可用凭据）。
func (h *dashHandler) client(r *http.Request, auth string) (*cgpt.Client, error) {
	return h.ch.Client(r.Context(), auth, nil)
}

// listAccounts 返回本渠道可用的账号列表，供面板下拉框切换。
//
// 只回展示必需的字段（凭据名 / 昵称 / 是否过期），**绝不回 token**（W3-07）。
// 匿名实例回一个匿名条目（让面板能显示“匿名通道”而不是空下拉框）。
func (h *dashHandler) listAccounts(w http.ResponseWriter, _ *http.Request) {
	if h.ch.Anonymous() {
		jsonOK(w, map[string]any{
			"accounts": []map[string]any{{
				"auth": "", "name": "匿名通道", "anon": true,
				"note": "匿名对话不落账号历史，因此没有会话列表",
			}},
		})
		return
	}
	entries, bad, err := h.ch.Store().List()
	if err != nil {
		jsonErr(w, http.StatusBadGateway, "读取凭据失败: "+err.Error())
		return
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]any{
			"auth": e.Name,
			"name": orEmpty(e.Cred.Nickname, e.Name),
			"uid":  e.Cred.UserID,
			// 过期不等于不可用（会话列表可能仍可读），只作展示提示
			"expired": e.Cred.AccessExpired(),
		})
	}
	jsonOK(w, map[string]any{"accounts": out, "bad_files": bad})
}

func orEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func (h *dashHandler) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

// authOf 取出面板选定的凭据名（`?auth=`）。缺失时返回空串 = 用插件默认优先级。
func authOf(r *http.Request) string { return strings.TrimSpace(r.URL.Query().Get("auth")) }

// listConvs 返回**一页**会话（单次上游请求）。
//
// 单页而不是全量（W3-84）：旧实现调 ConvListAll 串行翻页，会话多的账号会让
// 面板首屏等到十几秒（20 条/页 × N 页全走完才渲染）。现在分页交给前端：
// 一次只拉 limit 条，翻页再拉下一页。
func (h *dashHandler) listConvs(w http.ResponseWriter, r *http.Request) {
	c, err := h.client(r, authOf(r))
	if err != nil {
		jsonErr(w, http.StatusBadGateway, "打开客户端失败: "+err.Error())
		return
	}
	defer c.Close()
	if c.Anon() {
		jsonErr(w, http.StatusForbidden, "匿名通道没有会话列表（匿名对话不落账号历史）")
		return
	}
	offset := atoiDefault(r.URL.Query().Get("offset"), 0)
	limit := atoiDefault(r.URL.Query().Get("limit"), convPageSize)
	if limit <= 0 || limit > 100 {
		limit = convPageSize
	}
	order := strings.TrimSpace(r.URL.Query().Get("order"))
	if order != "created" {
		order = "updated"
	}
	page, err := c.T.ConvListPage(offset, limit, order)
	if err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}
	jsonOK(w, page)
}

// convDetail 返回单会话历史（只读，按轮归并）。
func (h *dashHandler) convDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/convs/")
	if id == "" || strings.Contains(id, "/") {
		jsonErr(w, http.StatusNotFound, "会话 ID 缺失或非法")
		return
	}
	c, err := h.client(r, authOf(r))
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

// atoiDefault 解析非负整数，缺省/非法回 def。
func atoiDefault(s string, def int) int {
	if strings.TrimSpace(s) == "" {
		return def
	}
	n := atoi(s)
	if n < 0 {
		return def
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