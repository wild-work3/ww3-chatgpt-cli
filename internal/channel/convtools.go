package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"regexp"
	"strings"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	"github.com/wild-work3/ww3-protocol/jsonl"
)

var convIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

type convParams struct {
	UID            string          `json:"uid"`
	Config         json.RawMessage `json:"config"`
	ConversationID string          `json:"conversation_id"`
	Offset         int             `json:"offset"`
	Limit          int             `json:"limit"`
	Order          string          `json:"order"`
	NumTurns       int             `json:"num_turns"`
	Title          string          `json:"title"`
	Confirm        bool            `json:"confirm"`
}

func (ch *Channel) convClient(params jsonl.RawMessage, method string) (*cgpt.Client, convParams, *jsonl.ErrObj) {
	var p convParams
	allowed := map[string]bool{"uid": true, "config": true}
	switch method {
	case "list":
		allowed["offset"], allowed["limit"], allowed["order"] = true, true, true
	case "history":
		allowed["conversation_id"], allowed["num_turns"] = true, true
	case "rename":
		allowed["conversation_id"], allowed["title"] = true, true
	case "delete":
		allowed["conversation_id"], allowed["confirm"] = true, true
	}
	var fields map[string]json.RawMessage
	if len(params) == 0 {
		return nil, p, errf("bad_params", "request", "参数必须是 JSON 对象")
	}
	d := json.NewDecoder(bytes.NewReader(params))
	d.DisallowUnknownFields()
	if err := d.Decode(&fields); err != nil || fields == nil {
		return nil, p, errf("bad_params", "request", "参数必须是 JSON 对象")
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, p, errf("bad_params", "request", "多余的 JSON 内容")
	}
	for k := range fields {
		if !allowed[k] {
			return nil, p, errf("bad_params", "request", "未知参数 %s", k)
		}
	}
	d = json.NewDecoder(bytes.NewReader(params))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return nil, p, errf("bad_params", "request", "参数类型错误: %v", err)
	}
	if strings.TrimSpace(p.UID) == "" || p.UID != strings.TrimSpace(p.UID) || p.UID == "auto" || p.UID == AnonymousUID || p.UID == RegionAnon || !convIDPattern.MatchString(p.UID) {
		return nil, p, errf("bad_params", "request", "必须提供明确的 uid 凭据文件名（不可使用 auto 或匿名）")
	}
	if method != "list" && !convIDPattern.MatchString(p.ConversationID) {
		return nil, p, errf("bad_params", "request", "conversation_id 格式无效")
	}
	if p.Offset < 0 || p.Limit < 0 || p.Limit > 100 || p.NumTurns < 0 || p.NumTurns > 100 {
		return nil, p, errf("bad_params", "request", "分页参数超出范围")
	}
	if method == "list" && p.Order != "" && p.Order != "updated" && p.Order != "created" {
		return nil, p, errf("bad_params", "request", "order 只支持 updated 或 created")
	}
	if method == "rename" && (strings.TrimSpace(p.Title) == "" || len(p.Title) > 256) {
		return nil, p, errf("bad_params", "request", "title 必须非空且不超过 256 字节")
	}
	if method == "delete" && !p.Confirm {
		return nil, p, errf("bad_params", "request", "删除必须显式传 confirm:true")
	}
	// Do not use Channel.Client: its credential resolution can silently fall back to anonymous.
	cred, err := ch.store.Load(p.UID)
	if err != nil {
		return nil, p, errf("not_found", "account", "凭据 %q 不存在或不可读取", p.UID)
	}
	if cred.CredKind() == cgpt.CredNone {
		return nil, p, errf("session_dead", "account", "凭据无可用登录材料")
	}
	c, err := ch.Client(context.Background(), p.UID, p.Config)
	if err != nil {
		return nil, p, mapClientErr(err)
	}
	if c.Anon() || c.Cred.Name != p.UID {
		c.Close()
		return nil, p, errf("session_dead", "account", "凭据不可用，拒绝匿名回退")
	}
	return c, p, nil
}

func (ch *Channel) ConvList(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	c, p, e := ch.convClient(params, "list")
	if e != nil {
		return nil, e
	}
	defer c.Close()
	items, total, err := c.T.ConvList(p.Offset, p.Limit, p.Order)
	if err != nil {
		return nil, mapClientErr(err)
	}
	return mustJSON(map[string]any{"items": items, "total": total}), nil
}
func (ch *Channel) ConvHistory(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	c, p, e := ch.convClient(params, "history")
	if e != nil {
		return nil, e
	}
	defer c.Close()
	d, err := c.T.ConvGet(p.ConversationID, p.NumTurns)
	if err != nil {
		return nil, mapClientErr(err)
	}
	return mustJSON(map[string]any{"conversation_id": d.ID, "title": d.Title, "turns": cgpt.ConvHistory(d), "page_info": d.PageInfo}), nil
}
func (ch *Channel) ConvRename(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	c, p, e := ch.convClient(params, "rename")
	if e != nil {
		return nil, e
	}
	defer c.Close()
	if err := c.T.ConvRename(p.ConversationID, p.Title); err != nil {
		return nil, mapClientErr(err)
	}
	return mustJSON(map[string]any{"ok": true, "conversation_id": p.ConversationID}), nil
}
func (ch *Channel) ConvDelete(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	c, p, e := ch.convClient(params, "delete")
	if e != nil {
		return nil, e
	}
	defer c.Close()
	if err := c.T.ConvDelete(p.ConversationID); err != nil {
		return nil, mapClientErr(err)
	}
	return mustJSON(map[string]any{"ok": true, "conversation_id": p.ConversationID}), nil
}
