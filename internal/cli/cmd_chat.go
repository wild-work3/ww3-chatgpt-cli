// cmd_chat.go —— 对话与生图的便利命令。
//
// chat   ：直连内核流式（chatgpt-cli JSONL 事件流，与 glm2cli 的 event.go 同构）；
//
//	每轮先发 item{step:"sentinel"}，因为 sentinel 预检天然要 3~6 秒。
//
// images ：生图，内部 spawn 自身 call 走真实 IPC（PLUGIN_CLI §4：自定义命令一律
//
//	复用 call 契约路径，不许有 CLI 专用捷径）。
package cli

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	pcli "github.com/wild-work3/ww3-protocol/cli"
	"github.com/wild-work3/ww3-protocol/plugin"
	"github.com/wild-work3/ww3-protocol/stat"
)

func registerChat(app *pcli.App, reg map[string]handler) {
	{
		c := app.Cmd("chat", "对话（流式；首页缓存 + token 预取，首字延迟接近 0）")
		prompt := c.Str("prompt", "", "提示词；\"-\" 或缺省时读 stdin")
		cid := c.Str("cid", "", "续聊会话 ID（首轮留空，meta 事件回传新 ID）")
		parent := c.Str("parent", "", "上一条 assistant 消息 ID（**留空自动从会话取当前分支叶子**；显式填错模型看不到上一轮的图）")
		model := c.Str("model", "", "模型 slug（auto|gpt-6|gpt-6-mini|…，不带渠道前缀）")
		search := c.Bool("search", false, "联网搜索（正文前缀 @Web search，模型会真去检索）")
		effort := c.Str("effort", cgpt.EffortAuto, "思考档位 off|auto|on（off=不要求思考，auto=交给上游自决，on=显式要求思考；语义是 hint 级，off 不保证无 CoT、on 不保证有 CoT）")
		title := c.Str("title", "", "生成完自动改会话标题")
		dryRun := c.Bool("dry-run", false, "只跑 sentinel 预检到 finalize，不消耗配额（验证凭据/算法是否仍有效）")
		cf := addCommon(c)
		reg["chat"] = func(*pcli.Command) int {
			return runChat(*prompt, *cid, *parent, *model, *title, *dryRun, *search, *effort, cf)
		}
	}
	{
		c := app.Cmd("images", "生图（文生图/参考图生图；spawn 自身 call 走 IPC 契约）")
		prompt := c.Str("prompt", "", "提示词；\"-\" 或缺省时读 stdin")
		n := c.Int("n", 1, "生成张数（1-4；多张串行，每张都要重走预检）")
		size := c.Str("size", "", "尺寸 WxH 或 auto（上游不收，会被忽略并在 note 说明）")
		ratio := c.Str("ratio", "", "画幅 w:h（上游不收，会被忽略）")
		refs := c.StrList("ref", "参考图：URL | 本地路径 | data URI，可重复")
		format := c.Str("format", "b64_json", "**输出**图返回形式 b64_json|url（与参考图无关；缺省 b64_json，url 会过期）")
		outDir := c.Str("out-dir", "", "落盘目录（缺省 <data>/images）")
		noSave := c.Bool("no-save", false, "只回 JSON 不落盘")
		raw := c.Bool("raw", false, "原样打印 result JSON（默认打落盘路径清单）")
		cf := addCommon(c)
		reg["images"] = func(*pcli.Command) int {
			return runImages(*prompt, n, *size, *ratio, refs, format, *outDir, *noSave, *raw, cf)
		}
	}
}

// runChat 直连内核流式对话。
func runChat(prompt, cid, parent, model, title string, dryRun, search bool, effort string, cf *common) int {
	e := newEnv(cf)
	// dry-run 不需要提示词（它只验证 sentinel 预检），要放在 readPrompt 之前
	if dryRun {
		ch0, c0, err := e.client(cf)
		if err != nil {
			e.fail(err)
			return code(err)
		}
		defer c0.Close()
		_ = ch0
		e.step("chat", "sentinel", map[string]any{"detail": "dry-run：只跑到 finalize"})
		sen, serr := c0.T.RunSentinel(c0.Anon())
		if serr != nil {
			e.fail(serr)
			return code(serr)
		}
		e.result("chat", map[string]any{
			"dry_run": true, "ok": true, "anon": c0.Anon(),
			"data_build": sen.Home.DataBuild, "dx_ops": sen.DXOps, "dx_alias": sen.DXAlias,
			"dx_unknown": sen.DXUnknown, "vm_steps": sen.VMSteps, "vm_ms": sen.VMElapsedMs,
			"pow_ms": sen.PowElapsed, "req_token_len": len(sen.ReqToken),
			"turnstile_len": len(sen.Turnstile),
			"home_ms":       sen.HomeMs, "prepare_ms": sen.PrepareMs, "finalize_ms": sen.FinalizeMs,
			"home_cached": sen.HomeCached, "scripts_n": len(sen.Home.Scripts), "html_size": sen.Home.HTMLSize,
			"token_ttl_s": sen.TokenTTL, "token_expire": sen.TokenExpire,
			"token_cached": sen.TokenCached, "cache_age_s": sen.CacheAgeSec,
			"difficulty": sen.Difficulty, "so_present": sen.SoPresent,
			"prepare_keys": sen.PrepareKeys, "finalize_keys": sen.FinalizeKeys,
			"drift": sen.Drift,
			"note":  "sentinel 全链路（首页→prepare→PoW→VM→Turnstile→finalize）已通过，未发对话请求",
		})
		return 0
	}

	p, err := readPrompt(prompt)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	if cid != "" && !isUUID(cid) {
		err := cgpt.NewErr(cgpt.CUsage, "--cid 必须是 UUID（形如 6ade9e1a-b3ec-83ec-a9fe-329375485d57）：%q", cid)
		e.fail(err)
		return code(err)
	}
	if parent != "" && !isUUID(parent) && parent != "client-created-root" {
		err := cgpt.NewErr(cgpt.CUsage, "--parent 必须是 UUID 或 client-created-root：%q", parent)
		e.fail(err)
		return code(err)
	}
	// 续轮但未给 --parent：内核会回查会话详情拿 current_node（零配额），
	// 失败则降级为 client-created-root 并发 warn 事件（见下方 ParentErr 处理）。
	ch, c, err := e.client(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	defer c.Close()

	newConv := cid == ""
	creq := &cgpt.ChatRequest{
		Prompt: p, Model: model, ConversationID: cid, ParentMsgID: parent, Search: search,
		Effort: effort,
		Anon:   c.Anon(),
	}
	e.step("chat", "sentinel", map[string]any{"detail": "sentinel 预检（优先消费预取 token；未命中才完整重走）"})

	var metaSent bool
	var lastText, lastReason, lastMsgID string
	var sentinelMs int64
	t0 := time.Now()
	cite := &cgpt.CitationFilter{} // 增量剥 <Cite refs={...}/>，否则正文里会夹带上游内部标记
	emitText := func(delta string) {
		if out := cite.Write(delta); out != "" {
			e.ev(&cgpt.Event{Type: "text", Cmd: "chat", Part: lastMsgID, Delta: out})
		}
	}
	res, cerr := c.T.Chat(e.ctx, creq, func(t *cgpt.Turn) {
		if !metaSent && t.ConversationID != "" {
			metaSent = true
			e.ev(&cgpt.Event{Type: "meta", Cmd: "chat", ConversationID: t.ConversationID,
				MessageID: t.AssistantID, Model: t.ModelSlug, New: newConv, TS: e.start.Unix()})
		}
		if t.AssistantID != "" {
			lastMsgID = t.AssistantID
		}
		// 正文：Turn.Text 是累计值，取后缀
		if s := t.Text; len(s) > len(lastText) && strings.HasPrefix(s, lastText) {
			emitText(s[len(lastText):])
			lastText = s
		} else if s != "" && s != lastText {
			// 上游改写了已发出的前缀（罕见）：整段重发并告知（不猜差分）
			emitText(s)
			lastText = s
		}
		if s := t.Reasoning; len(s) > len(lastReason) && strings.HasPrefix(s, lastReason) {
			// 思考正文无条件输出（W3-32：有就发，没有就不发；不做渠道级开关）。
			// 是否真的走了思考看 result 的 turn_use_case（上游唯一客观证据）。
			e.ev(&cgpt.Event{Type: "reasoning", Cmd: "chat", Part: t.AssistantID, Delta: s[len(lastReason):]})
			lastReason = s
		}
		// 图片：上游给 sediment:// 指针，CLI 不做下载（chat 命令只报事实）
		if len(t.Images) > len(imagesSent) {
			for i := len(imagesSent); i < len(t.Images); i++ {
				img := t.Images[i]
				e.ev(&cgpt.Event{Type: "image", Cmd: "chat", URL: img.Pointer, Index: i,
					Data: mustJSON(map[string]any{"asset_pointer": img.Pointer, "mime_type": img.MimeType,
						"width": img.Width, "height": img.Height, "size_bytes": img.SizeBytes})})
			}
			imagesSent = append(imagesSent, t.Images...)
		}
	})
	_ = sentinelMs
	if cerr != nil {
		e.fail(cerr)
		ch.Record(cgptStatRecord(model, false, cerr, e.start, cf))
		return code(cerr)
	}
	if res == nil || res.Turn == nil {
		err := cgpt.NewErr(cgpt.CUpstream, "上游未返回任何内容")
		e.fail(err)
		return code(err)
	}
	if !metaSent {
		e.ev(&cgpt.Event{Type: "meta", Cmd: "chat", ConversationID: res.Turn.ConversationID,
			MessageID: res.Turn.AssistantID, Model: res.Turn.ModelSlug, New: newConv, TS: e.start.Unix()})
	}
	// parent 自动推断的痕迹：推断成功时 result 里带 parent_auto:true，
	// 失败发 warn（不阻断，本轮会变成新分支）
	if res.ParentErr != "" {
		e.warn("parent_auto_failed", "无法自动取到 parent_message_id（已降级为 client-created-root，本轮会成为新分支）: "+res.ParentErr)
	}
	if res.Turn.FinishReason == "incomplete" {
		// 截断：绝不伪造 done（R36）
		err := cgpt.NewErr(cgpt.CStreamTruncated, "上游流被截断（未收到 [DONE]），正文可能不完整")
		e.fail(err)
		ch.Record(cgptStatRecord(model, false, err, e.start, cf))
		return code(err)
	}
	if tail := cite.Flush(); tail != "" {
		e.ev(&cgpt.Event{Type: "text", Cmd: "chat", Part: lastMsgID, Delta: tail})
	}
	imgs := make([]string, 0, len(res.Turn.Images))
	for _, im := range res.Turn.Images {
		imgs = append(imgs, im.Pointer)
	}
	e.ev(&cgpt.Event{Type: "done", Cmd: "chat", Frames: res.Turn.Frames,
		ElapsedMS: time.Since(e.start).Milliseconds(), Finished: true, Images: imgs,
		TextChars: len([]rune(res.Turn.Text)), ReasoningChars: len([]rune(res.Turn.Reasoning)),
		Model: res.Turn.ModelSlug, ConversationID: res.Turn.ConversationID, MessageID: res.Turn.AssistantID})
	// 额度与真实路由：这是 chatgpt 唯一能拿到的「用量」事实
	if res.Turn.PlanType != "" || len(res.Turn.Limits) > 0 {
		e.result("chat", map[string]any{
			"conversation_id": res.Turn.ConversationID, "message_id": res.Turn.AssistantID,
			"model": res.Turn.ModelSlug, "plan_type": res.Turn.PlanType,
			"search": res.Turn.Search, "tool_name": res.Turn.ToolName,
			// thinking：turn_use_case 是上游确认「本轮真的走了思考」的唯一客观证据。
			// effort 回显请求档位；thought 是**实际**是否出了 CoT（两者可以不一致，
			// 契约是 hint 级：on 不保证有、off 不保证无）。
			"effort":        cgpt.NormalizeEffort(effort),
			"turn_use_case": res.Turn.TurnUseCase, "cot_version": res.Turn.CotVersion,
			"thought":          len(res.Turn.Reasoning) > 0,
			"reasoning_chars":  len([]rune(res.Turn.Reasoning)),
			"reasoning_titles": res.Turn.ReasoningTitles,
			"reasoning_recap":  res.Turn.ReasoningRecap,
			"frames":           res.Turn.Frames, "elapsed_ms": time.Since(t0).Milliseconds(),
			"images": imgs, "limits": res.Turn.Limits,
			// parent_message_id：续轮必须对，否则模型看不到上一轮（含图）
			"parent_message_id": res.ParentUsed,
			"parent_auto":       res.ParentAuto,
			// 分段耗时：定位「首字慢」到底慢在哪（sentinel / conduit / 上游推理）
			"sentinel_ms": res.SentinelMs, "conduit_ms": res.ConduitMs,
			"first_byte_ms": res.Turn.FirstTokenMs,
			"home_cached":   res.Sentinel != nil && res.Sentinel.HomeCached,
			"token_cached":  res.Sentinel != nil && res.Sentinel.TokenCached,
			"drift":         res.Sentinel != nil && res.Sentinel.Drift != nil && res.Sentinel.Drift.Level != "",
			"note":          "chatgpt 上游不提供 token 用量，只有额度计数（limits）",
		})
	} else {
		e.result("chat", map[string]any{"conversation_id": res.Turn.ConversationID,
			"message_id": res.Turn.AssistantID, "model": res.Turn.ModelSlug,
			"effort":        cgpt.NormalizeEffort(effort),
			"turn_use_case": res.Turn.TurnUseCase, "cot_version": res.Turn.CotVersion,
			"thought":          len(res.Turn.Reasoning) > 0,
			"reasoning_chars":  len([]rune(res.Turn.Reasoning)),
			"reasoning_titles": res.Turn.ReasoningTitles,
			"reasoning_recap":  res.Turn.ReasoningRecap})
	}
	if title != "" && res.Turn.ConversationID != "" {
		if terr := c.T.ConvRename(res.Turn.ConversationID, title); terr != nil {
			e.warn("rename_failed", "改标题失败: "+terr.Error())
		}
	}
	ch.Record(cgptStatRecord(model, true, nil, e.start, cf))
	return 0
}

// imagesSent 记录已发出的图片指针（闭包里追加，避免重复发事件）。
var imagesSent []cgpt.ImageRef

// isUUID 粗校验（8-4-4-4-12）。
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
				return false
			}
		}
	}
	return true
}

// cgptStatRecord 构造一条 chat 流水（token 未上报记 -1）。
func cgptStatRecord(model string, ok bool, err error, start time.Time, cf *common) stat.Record {
	kind := ""
	if err != nil {
		kind, _ = cgpt.KindAndScope(err)
	}
	m := model
	if m != "" {
		m = "chatgpt/" + m
	}
	return stat.Record{Kind: "chat", Account: *cf.auth, Model: m, OK: ok, ErrKind: kind,
		TimeMs:       int(time.Since(start).Milliseconds()),
		PromptTokens: -1, CompletionTokens: -1, TotalTokens: -1, CachedTokens: -1}
}

// ── images（spawn 自身 call 走真实 IPC） ──

type imageEntry struct {
	URL           string `json:"url,omitempty"`
	B64           string `json:"b64_json,omitempty"`
	MimeType      string `json:"mime_type,omitempty"`
	Width         int    `json:"width,omitempty"`
	Height        int    `json:"height,omitempty"`
	RevisedPrompt string `json:"revised_prompt,omitempty"`
	Index         int    `json:"index,omitempty"`
	Pointer       string `json:"asset_pointer,omitempty"`
}

type imagesResult struct {
	Created     int64        `json:"created"`
	Data        []imageEntry `json:"data"`
	AspectRatio string       `json:"aspect_ratio,omitempty"`
	Note        string       `json:"note,omitempty"`
}

func runImages(prompt string, n *int, size, ratio string, refs *[]string, format *string, outDir string, noSave, raw bool, cf *common) int {
	dataDir := pcli.ResolveData(*cf.data)
	e := newEnv(cf)
	p, err := readPrompt(prompt)
	if err != nil {
		fmt.Fprintln(os.Stderr, "chatgpt:", err)
		return 2
	}
	if *n < 1 || *n > 4 {
		fmt.Fprintln(os.Stderr, "chatgpt: --n 取值 1-4")
		return 2
	}
	// 参考图进 IPC params：本地文件读成 b64（绝不传本地路径，W3-07）
	imgs := make([]map[string]any, 0, len(*refs))
	for i, ref := range *refs {
		switch {
		case strings.HasPrefix(ref, "http://"), strings.HasPrefix(ref, "https://"):
			imgs = append(imgs, map[string]any{"url": ref})
		case strings.HasPrefix(ref, "data:"):
			mime, payload, derr := parseDataURI(ref)
			if derr != nil {
				fmt.Fprintln(os.Stderr, "chatgpt:", derr)
				return 2
			}
			imgs = append(imgs, map[string]any{"b64_json": payload, "mime_type": mime})
		default:
			mime, merr := extMime(ref)
			if merr != nil {
				fmt.Fprintln(os.Stderr, "chatgpt:", merr)
				return 2
			}
			b, rerr := os.ReadFile(ref)
			if rerr != nil {
				fmt.Fprintln(os.Stderr, "chatgpt:", rerr)
				return 2
			}
			fmt.Fprintf(os.Stderr, "参考图 %d：%s（%d 字节，%s）\n", i+1, filepath.Base(ref), len(b), mime)
			imgs = append(imgs, map[string]any{"b64_json": base64.StdEncoding.EncodeToString(b), "mime_type": mime})
		}
	}
	params := map[string]any{"prompt": p, "n": *n, "response_format": *format}
	if ratio != "" {
		params["aspect_ratio"] = ratio
	}
	if size != "" {
		params["size"] = size
	}
	if len(imgs) > 0 {
		params["images"] = imgs
	}
	if *cf.auth != "" {
		params["uid"] = *cf.auth
	}
	if *cf.config != "" {
		b, cerr := configBytes(*cf.config)
		if cerr != nil {
			fmt.Fprintln(os.Stderr, "chatgpt:", cerr)
			return 2
		}
		params["config"] = json.RawMessage(b)
	}
	// spawn 自身 call：与 core 完全同一条 IPC 路径（§4 纪律）
	exe, eerr := os.Executable()
	if eerr != nil {
		fmt.Fprintln(os.Stderr, "chatgpt:", eerr)
		return 1
	}
	spec := plugin.Spec{Exe: exe, Args: []string{"call", "--data", dataDir}}
	msg, rerr := plugin.RunOnce(mainCtx, spec, "images.generate", params, nil)
	if rerr != nil {
		fmt.Fprintln(os.Stderr, "chatgpt:", rerr)
		return 1
	}
	if !msgOK(&msg) {
		printErrObj(msg.Error)
		return 1
	}
	if raw {
		return writePretty(msg.Result)
	}
	var res imagesResult
	if err := json.Unmarshal(msg.Result, &res); err != nil {
		fmt.Fprintf(os.Stderr, "chatgpt: 解析 result 失败: %v\n原始 result：%s\n", err, truncStr(string(msg.Result), 400))
		return 1
	}
	if res.Note != "" {
		fmt.Fprintln(os.Stderr, "note:", res.Note)
	}
	if noSave {
		return writePretty(msg.Result)
	}
	dir := outDir
	if dir == "" {
		dir = filepath.Join(dataDir, "images")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "chatgpt:", err)
		return 1
	}
	for i, it := range res.Data {
		path, serr := saveEntry(dir, res.Created, i, &it)
		if serr != nil {
			fmt.Fprintf(os.Stderr, "chatgpt: 第 %d 张落盘失败: %v\n", i+1, serr)
			return 1
		}
		fmt.Println(path)
	}
	_ = e
	return 0
}
