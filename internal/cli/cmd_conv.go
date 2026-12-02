// cmd_conv.go —— 会话管理便利命令（chatgpt 私有能力，ww3 未定义；与 glm2cli 对齐）。
//
// 事件契约沿用 glm2cli 事件流：list/history 逐条 item + done/result{count}；其余单 result。
//
// 与 glm 的语义差异（都是上游决定的，不是实现偷懒）：
//   - conv-stop 用 **conversation_id**（不是 message_id），且需要当轮 `x-conduit-token`
//     （conduit 只有 60 秒寿命，CLI 现取现用；拿不到就退回无 conduit 尝试，失败则明确报错）；
//   - conv-delete 是 **DELETE 硬删除**（glm 的 bulk_delete 是软删）；
//   - **没有 conv-read**：chatgpt 没有「标记已读」概念（抓包 47 个端点零命中，会话列表也无未读计数）。
package cli

import (
	"encoding/json"
	"os"
	"strings"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	pcli "github.com/wild-work3/ww3-protocol/cli"
)

func mustCID(v string) (string, error) {
	if v == "" {
		return "", cgpt.NewErr(cgpt.CUsage, "缺少 --cid（会话 ID）")
	}
	if !isUUID(v) {
		return "", cgpt.NewErr(cgpt.CUsage, "--cid 必须是 UUID：%q", v)
	}
	return v, nil
}

func registerConv(app *pcli.App, reg map[string]handler) {
	{
		c := app.Cmd("conv-list", "会话列表（内部翻页取全量）")
		limit := c.Int("limit", 50, "单页条数（翻页取全量时用）")
		grep := c.Str("grep", "", "按标题子串过滤")
		cf := addCommon(c)
		reg["conv-list"] = func(*pcli.Command) int { return runConvList(*limit, *grep, cf) }
	}
	{
		c := app.Cmd("conv-show", "会话详情（标题 / 时间 / 消息条数）")
		cid := c.Str("cid", "", "会话 ID（UUID）")
		cf := addCommon(c)
		reg["conv-show"] = func(*pcli.Command) int { return runConvShow(*cid, cf) }
	}
	{
		c := app.Cmd("conv-history", "单会话历史（按轮归并）")
		cid := c.Str("cid", "", "会话 ID（UUID）")
		turns := c.Int("turns", 50, "取最近多少轮（num_turns）")
		raw := c.Bool("raw", false, "附带上游原始 messages 数组")
		cf := addCommon(c)
		reg["conv-history"] = func(*pcli.Command) int { return runConvHistory(*cid, *turns, *raw, cf) }
	}
	{
		c := app.Cmd("conv-rename", "改会话标题")
		cid := c.Str("cid", "", "会话 ID（UUID）")
		title := c.Str("title", "", "新标题（必填）")
		cf := addCommon(c)
		reg["conv-rename"] = func(*pcli.Command) int { return runConvRename(*cid, *title, cf) }
	}
	{
		c := app.Cmd("conv-delete", "删会话（--cid 可重复；DELETE 硬删除，不可恢复）")
		cids := c.StrList("cid", "会话 ID（UUID），可重复")
		yes := c.Bool("yes", false, "确认删除（防误操作）")
		cf := addCommon(c)
		reg["conv-delete"] = func(*pcli.Command) int { return runConvDelete(cids, *yes, cf) }
	}
	{
		c := app.Cmd("conv-stop", "停止正在生成的回答（按 conversation_id，需要当轮 conduit）")
		cid := c.Str("cid", "", "会话 ID（UUID）")
		cf := addCommon(c)
		reg["conv-stop"] = func(*pcli.Command) int { return runConvStop(*cid, cf) }
	}
}

func runConvList(limit int, grep string, cf *common) int {
	e := newEnv(cf)
	_, c, err := e.client(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	defer c.Close()
	if c.Anon() {
		err := cgpt.NewErr(cgpt.CAuth, "匿名通道没有会话列表（匿名对话不落账号历史）")
		e.fail(err)
		return code(err)
	}
	list, err := c.T.ConvListAll("updated")
	if err != nil {
		e.fail(err)
		return code(err)
	}
	n := 0
	for _, it := range list {
		if grep != "" && !strings.Contains(it.Title, grep) {
			continue
		}
		e.ev(&cgpt.Event{Type: "item", Cmd: "conv-list", Data: mustJSON(it)})
		n++
	}
	e.result("conv-list", map[string]any{"count": n, "total": len(list)})
	return 0
}

func runConvShow(cid string, cf *common) int {
	e := newEnv(cf)
	_, c, err := e.client(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	defer c.Close()
	id, err := mustCID(cid)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	d, derr := c.T.ConvGet(id, 1)
	if derr != nil {
		e.fail(derr)
		return code(derr)
	}
	e.result("conv-show", map[string]any{
		"conversation_id": d.ID, "title": d.Title,
		"messages": len(d.Messages), "page_info": d.PageInfo,
		// current_node = 树叶子 = 下一轮的 parent_message_id（chat --cid 不给 --parent 时用它）
		"current_node": d.CurrentNode,
		"parent_tip":   cgpt.ConvTip(d),
	})
	return 0
}

func runConvHistory(cid string, turns int, raw bool, cf *common) int {
	e := newEnv(cf)
	_, c, err := e.client(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	defer c.Close()
	id, err := mustCID(cid)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	if turns <= 0 {
		turns = 50
	}
	d, derr := c.T.ConvGet(id, turns)
	if derr != nil {
		e.fail(derr)
		return code(derr)
	}
	if raw {
		e.result("conv-history", map[string]any{"conversation_id": d.ID, "messages": d.Messages})
		return 0
	}
	ms := cgpt.ConvHistory(d)
	if len(ms) == 0 {
		e.warn("history_empty", "会话没有可读轮次（可能只有隐藏的系统消息）")
	}
	for i := range ms {
		e.ev(&cgpt.Event{Type: "item", Cmd: "conv-history", Index: i, Data: mustJSON(ms[i])})
	}
	e.result("conv-history", map[string]any{"count": len(ms), "conversation_id": d.ID, "title": d.Title,
		// 续聊提示：下一条 chat --cid <id> 不加 --parent 也能接上（内部自动取这个值）
		"parent_tip": cgpt.ConvTip(d)})
	return 0
}

func runConvRename(cid, title string, cf *common) int {
	e := newEnv(cf)
	_, c, err := e.client(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	defer c.Close()
	id, err := mustCID(cid)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	if strings.TrimSpace(title) == "" {
		err := cgpt.NewErr(cgpt.CUsage, "--title 不能为空")
		e.fail(err)
		return code(err)
	}
	if rerr := c.T.ConvRename(id, title); rerr != nil {
		e.fail(rerr)
		return code(rerr)
	}
	e.result("conv-rename", map[string]any{"ok": true, "conversation_id": id, "title": title})
	return 0
}

func runConvDelete(cids *[]string, yes bool, cf *common) int {
	e := newEnv(cf)
	_, c, err := e.client(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	defer c.Close()
	if !yes {
		err := cgpt.NewErr(cgpt.CUsage, "删除不可恢复（上游是硬删）：加 --yes 确认")
		e.fail(err)
		return code(err)
	}
	ids := make([]string, 0, len(*cids))
	for _, s := range *cids {
		id, cerr := mustCID(s)
		if cerr != nil {
			e.fail(cerr)
			return code(cerr)
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		err := cgpt.NewErr(cgpt.CUsage, "至少给一个 --cid")
		e.fail(err)
		return code(err)
	}
	failed := 0
	for _, id := range ids {
		if derr := c.T.ConvDelete(id); derr != nil {
			e.warn("delete_failed", "删除 "+id+" 失败: "+derr.Error())
			failed++
		}
	}
	e.result("conv-delete", map[string]any{"ok": failed == 0, "deleted": len(ids) - failed, "failed": failed})
	if failed > 0 {
		return int(cgpt.CUpstream)
	}
	return 0
}

// runConvStop 停止生成。
//
// 上游要求 body 里是 conversation_id（不是 message_id），并且带当轮 `x-conduit-token`。
// conduit 只有 60 秒寿命且每轮不同，CLI 现取一次（prepare）再 stop；拿不到 conduit
// 就退回无 conduit 尝试（实测可能仍成功，但失败时错误信息要说清）。
func runConvStop(cid string, cf *common) int {
	e := newEnv(cf)
	_, c, err := e.client(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	defer c.Close()
	id, err := mustCID(cid)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	conduit := ""
	if !c.Anon() {
		if cd, cerr := c.T.PrepareConduit(id); cerr == nil {
			conduit = cd
		}
	}
	if serr := c.T.ConvStop(id, conduit); serr != nil {
		e.fail(serr)
		return code(serr)
	}
	e.result("conv-stop", map[string]any{"ok": true, "conversation_id": id,
		"conduit_used": conduit != "", "note": "上游按 conversation_id 中止，不是按 message_id"})
	return 0
}

// cidJSON 便于调试时直接看原始会话对象。
func cidJSON(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

var _ = os.Stdout
