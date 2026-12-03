package cgpt

// 会话管理：列表 / 详情 / 历史 / 改名 / 删除 / 中止。
//
// 与 glm2cli 的差异（都因为上游语义不同，不是偷懒）：
//   - glm 的 conv-stop / conv-read 用 message_id（history_id）；chatgpt 的
//     stop_conversation 用 **conversation_id**，且需要当轮的 x-conduit-token；
//   - chatgpt **没有** conv-read（无未读计数，抓包 47 个端点扫 read|unread 零命中）；
//   - 会话详情结构在 2026-10 改过：`mapping` 变成 null，正文在 `messages` 数组里
//     （chatgpt2api 的 `_extract_search_result` 还在遍历 mapping，会拿到空）。

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// 会话端点。
//
// 注意单数/复数不是笔误，上游确实两套并存且**返回结构不同**（实测）：
//
//	GET /backend-api/conversation/<id>     → mapping 树（旧形状，正文要自己走树）
//	GET /backend-api/conversations/<id>    → messages 数组 + page_info（新形状）
//
// 本项目读正文用**复数**那条（messages 已是线性数组，不需要遍历 mapping）；
// 改名/删除用单数 + /id/ 段（那是另一族端点）。
const (
	PathConversations    = "/backend-api/conversations"
	PathConversationByID = "/backend-api/conversations/%s"
	PathConvRename       = "/backend-api/conversation/id/%s/rename"
	PathConvDelete       = "/backend-api/conversation/id/%s"
	PathStopConversation = "/backend-api/stop_conversation"
	PathConvInit         = "/backend-api/conversation/init"
)

// ConvItem 是会话列表的一行（只取常用字段）。
type ConvItem struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	CreateTime  string  `json:"create_time"`
	UpdateTime  string  `json:"update_time"`
	Snippet     string  `json:"snippet,omitempty"`
	IsArchived  bool    `json:"is_archived"`
	IsStarred   bool    `json:"is_starred"`
	IsTemporary bool    `json:"is_temporary_chat"`
	WorkspaceID *string `json:"workspace_id"`
}

// ConvList 返回会话列表（一页）。
//
// limit 缺省 20；offset 用于翻页。order 缺省 "updated"。
func (t *Transport) ConvList(offset, limit int, order string) ([]ConvItem, int, error) {
	if limit <= 0 {
		limit = 20
	}
	if order == "" {
		order = "updated"
	}
	q := url.Values{}
	q.Set("exclude_conversation_origin", "tpp")
	q.Set("expand", "false")
	q.Set("hide_snorlax", "false")
	q.Set("is_archived", "false")
	q.Set("is_starred", "false")
	q.Set("limit", itoa(limit))
	q.Set("order", order)
	q.Set("offset", itoa(offset))
	st, m, raw, err := t.DoJSON("GET", PathConversations+"?"+q.Encode(), nil, nil)
	if err != nil {
		return nil, 0, err
	}
	if st != 200 {
		return nil, 0, StatusError("GET", PathConversations, st, raw)
	}
	var items []ConvItem
	if arr, ok := m["items"].([]any); ok {
		b, _ := json.Marshal(arr)
		_ = json.Unmarshal(b, &items)
	}
	total := int(i64(m["total"]))
	return items, total, nil
}

// ConvPage 是一页会话列表（带翻页元数据，供面板/CLI 直接使用）。
//
// 为什么不直接暴露 ConvList 的三个返回值：面板需要知道「还有没有下一页」，
// 而这只能由 offset+items 长度+total 三者共同决定；把判定留在插件里，
// 调用方就不用各自再推一遍（推错就会出现「下一页永远空」或「死循环」）。
type ConvPage struct {
	Items    []ConvItem `json:"items"`
	Total    int        `json:"total"`
	Offset   int        `json:"offset"`
	Limit    int        `json:"limit"`
	HasPrev  bool       `json:"has_prev"`
	HasNext  bool       `json:"has_next"`
}

// ConvListPage 取一页并补齐翻页元数据（单次上游请求，不预取）。
//
// 面板加载路径必须用它，**不能用 ConvListAll**：全量分页是串行 N 次上游请求，
// 会话多的账号会让面板首屏等到十几秒（W3-84）。
func (t *Transport) ConvListPage(offset, limit int, order string) (*ConvPage, error) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 20
	}
	items, total, err := t.ConvList(offset, limit, order)
	if err != nil {
		return nil, err
	}
	return &ConvPage{
		Items:   items,
		Total:   total,
		Offset:  offset,
		Limit:   limit,
		HasPrev: offset > 0,
		HasNext: len(items) > 0 && offset+len(items) < total,
	}, nil
}

// ConvListAll 翻页取全量（上限 50 页，防上游 total 异常时死循环）。
//
// 只给"导出全部"这类显式动作使用，**不要放进面板首屏加载路径**（见 ConvListPage）。
func (t *Transport) ConvListAll(order string) ([]ConvItem, error) {
	var all []ConvItem
	for page := 0; page < 50; page++ {
		items, total, err := t.ConvList(len(all), 20, order)
		if err != nil {
			return all, err
		}
		all = append(all, items...)
		if len(items) == 0 || len(all) >= total {
			break
		}
	}
	return all, nil
}

// ConvDetail 是会话详情（messages 数组形态）。
//
// 两套端点都带 current_node（**树的最新叶子**），这就是下一轮的 parent_message_id。
// 单数端点额外带 mapping（父/子关系），复数端点给线性 messages。
type ConvDetail struct {
	ID          string           `json:"id"`
	Title       string           `json:"title"`
	Messages    []map[string]any `json:"messages"`
	PageInfo    map[string]any   `json:"page_info"`
	CurrentNode string           `json:"-"` // 树叶子（= 下一轮 parent_message_id）
	Mapping     map[string]any   `json:"-"` // 单数端点才有；节点 {id,parent,children,message}
}

// ConvGet 取会话详情。
//
// 2026-10 起响应里 `mapping` 为 null，正文在 `messages` 数组（按时间正序）。
func (t *Transport) ConvGet(convID string, numTurns int) (*ConvDetail, error) {
	if convID == "" {
		return nil, NewErr(CUsage, "会话 ID 不能为空")
	}
	if numTurns <= 0 {
		numTurns = 50
	}
	p := fmt.Sprintf(PathConversationByID, convID) + "?num_turns=" + itoa(numTurns) + "&include_has_versions=true"
	st, m, raw, err := t.DoJSON("GET", p, nil, nil)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, StatusError("GET", p, st, raw)
	}
	d := &ConvDetail{ID: convID}
	d.Title = str(m["title"])
	d.CurrentNode = str(m["current_node"])
	if mp, ok := m["mapping"].(map[string]any); ok {
		d.Mapping = mp
	}
	if arr, ok := m["messages"].([]any); ok {
		for _, it := range arr {
			if im, ok := it.(map[string]any); ok {
				d.Messages = append(d.Messages, im)
			}
		}
	}
	// 兼容旧形状：mapping 树（老端点返回，新端点给 null）。这里只做「有就用」的兜底。
	if len(d.Messages) == 0 {
		if d.Mapping != nil {
			for _, v := range d.Mapping {
				node, ok := v.(map[string]any)
				if !ok {
					continue
				}
				if msg, ok := node["message"].(map[string]any); ok {
					d.Messages = append(d.Messages, msg)
				}
			}
		}
	}
	if pi, ok := m["page_info"].(map[string]any); ok {
		d.PageInfo = pi
	}
	return d, nil
}

// ConvTip 取「下一轮该接在哪条消息后面」，即树的最新叶子。
//
// 三级策略（越靠前越可信）：
//  1. `current_node` —— 上游直接给的树叶子，**最准**（分支/重问/改图后仍然对）；
//  2. 从 current_node 沿 mapping.children 走到叶子（current_node 为空时）；
//  3. 最后一条可见 assistant 消息（无 mapping 又无 current_node 的兼容情形）。
//
// 为什么不直接用「最后一条 assistant」：树有分支时（edit 重问、改图），
// messages 数组里可能同时存在多条同层 assistant，最后一条不一定是当前分支的叶子。
func ConvTip(d *ConvDetail) string {
	if d == nil {
		return ""
	}
	if d.CurrentNode != "" && d.CurrentNode != "client-created-root" {
		return d.CurrentNode
	}
	// 从 current_node（或根）沿 children 走到叶子
	if d.Mapping != nil {
		cur := d.CurrentNode
		if cur == "" {
			cur = "client-created-root"
		}
		for i := 0; i < 10000; i++ {
			node, ok := d.Mapping[cur].(map[string]any)
			if !ok {
				break
			}
			kids, _ := node["children"].([]any)
			if len(kids) == 0 {
				break
			}
			if s, ok := kids[len(kids)-1].(string); ok {
				cur = s
			}
		}
		if cur != "" && cur != "client-created-root" {
			return cur
		}
	}
	// 最后一道兜底：messages 里最后一条可见 assistant
	for i := len(d.Messages) - 1; i >= 0; i-- {
		if m := d.Messages[i]; VisibleAssistant(m) {
			if id := str(m["id"]); id != "" {
				return id
			}
		}
	}
	return ""
}

// MsgTurn 是从会话详情里提取的一轮（用户提问 + 助手回答）。
type MsgTurn struct {
	UserText  string     `json:"user"`
	Assistant string     `json:"assistant,omitempty"`
	Reasoning string     `json:"reasoning,omitempty"`
	Images    []ImageRef `json:"images,omitempty"`
	// Search 该轮是否触发了联网搜索
	Search bool `json:"search,omitempty"`
	// CreatedAt 该轮用户消息的时间（float 秒）
	CreatedAt float64 `json:"created_at,omitempty"`
}

// ConvHistory 把详情整理成「轮」的列表（只保留可见正文）。
//
// 过滤规则与 SSE 解析一致：assistant + 非隐藏 + recipient=all + channel=final。
// 工具消息（role=tool）里的图单独抽出来挂到当前轮上。
func ConvHistory(d *ConvDetail) []MsgTurn {
	var turns []MsgTurn
	var cur *MsgTurn
	for _, m := range d.Messages {
		a, _ := m["author"].(map[string]any)
		role := str(a["role"])
		switch role {
		case "user":
			if cur != nil {
				turns = append(turns, *cur)
			}
			cur = &MsgTurn{
				UserText:  StripSearchPrefix(PartsText(m)),
				CreatedAt: floatOr(m["create_time"]),
			}
			if len(cur.UserText) != len(PartsText(m)) {
				cur.Search = true
			}
			// 用户消息里也可能带图（多模态输入）
			if c, ok := m["content"].(map[string]any); ok {
				if ct := str(c["content_type"]); ct == "multimodal_text" {
					cur.Images = append(cur.Images, ImagesOf(m)...)
				}
			}
		case "assistant":
			if cur == nil {
				continue
			}
			ch := str(m["channel"])
			rc := str(m["recipient"])
			if rc == "web.run" {
				cur.Search = true
				continue
			}
			if ch == "analysis" {
				if s := PartsText(m); s != "" {
					cur.Reasoning += s
				}
				continue
			}
			if VisibleAssistant(m) {
				if s := PartsText(m); s != "" {
					cur.Assistant += s
				}
			}
		case "tool":
			if cur == nil {
				continue
			}
			for _, r := range ImagesOf(m) {
				r.FileID = strings.TrimPrefix(strings.TrimPrefix(r.Pointer, "sediment://"), "file-service://")
				cur.Images = append(cur.Images, r)
			}
		}
	}
	if cur != nil {
		turns = append(turns, *cur)
	}
	// 剥掉上游引用标记（网页格式，OpenAI 兼容协议没有）
	for i := range turns {
		turns[i].Assistant = StripCitations(turns[i].Assistant)
	}
	return turns
}

// ConvRename 改标题。
//
// 路径是 **单数 conversation + /id/ 段**：`/backend-api/conversation/id/<id>/rename`。
// （`/conversations/<id>` 是 GET 详情，PUT/PATCH 不是改名。）
func (t *Transport) ConvRename(convID, title string) error {
	if convID == "" {
		return NewErr(CUsage, "会话 ID 不能为空")
	}
	p := fmt.Sprintf(PathConvRename, convID)
	st, _, raw, err := t.DoJSON("POST", p, map[string]string{"title": title}, nil)
	if err != nil {
		return err
	}
	if st != 200 {
		return StatusError("POST", p, st, raw)
	}
	return nil
}

// ConvDelete 硬删除一个会话（不可恢复）。
//
// chatgpt2api 用的是 `PATCH {"is_visible":false}` 软删，那是旧路径；
// 现在真实网页走 DELETE，返回 {"success":true}。
func (t *Transport) ConvDelete(convID string) error {
	if convID == "" {
		return NewErr(CUsage, "会话 ID 不能为空")
	}
	p := fmt.Sprintf(PathConvDelete, convID)
	st, _, raw, err := t.DoJSON("DELETE", p, nil, nil)
	if err != nil {
		return err
	}
	if st != 200 {
		return StatusError("DELETE", p, st, raw)
	}
	return nil
}

// ConvStop 中止服务端正在进行的生成。
//
// 与 glm2cli 语义不同：glm 用 message_id，chatgpt 用 **conversation_id**，
// 且真实网页会带当轮的 x-conduit-token（conduit 只有 60 秒有效）。
// conduit 为空时也照发（上游不校验时能过；校验失败则回错误，由调用方决定是否忽略）。
func (t *Transport) ConvStop(convID, conduit string) error {
	if convID == "" {
		return NewErr(CUsage, "会话 ID 不能为空")
	}
	extra := map[string]string{"content-type": "application/json"}
	if conduit != "" {
		extra["x-conduit-token"] = conduit
	}
	st, _, raw, err := t.DoJSON("POST", PathStopConversation, map[string]any{
		"conversation_id":     convID,
		"exclude_async_types": []any{},
	}, extra)
	if err != nil {
		return err
	}
	if st != 200 {
		return StatusError("POST", PathStopConversation, st, raw)
	}
	return nil
}

// ConvInit 调 conversation/init（零配额），返回 conversation_detail_metadata。
//
// 这是**零配额查额度**的端点（含 limits_progress / file_attachment_limits）。
func (t *Transport) ConvInit(convID string, systemHints []string) (map[string]any, error) {
	body := map[string]any{
		"conversation_id":         nil,
		"conversation_origin":     nil,
		"gizmo_id":                nil,
		"requested_default_model": nil,
		"system_hints":            nil,
		"timezone":                "Asia/Shanghai",
		"timezone_offset_min":     -480,
	}
	if convID != "" {
		body["conversation_id"] = convID
	}
	if len(systemHints) > 0 {
		body["system_hints"] = systemHints
	}
	st, m, raw, err := t.DoJSON("POST", PathConvInit, body, nil)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, StatusError("POST", PathConvInit, st, raw)
	}
	if md, ok := m["conversation_detail_metadata"].(map[string]any); ok {
		return md, nil
	}
	return m, nil
}

func floatOr(v any) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	return 0
}
