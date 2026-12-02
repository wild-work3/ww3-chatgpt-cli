// cmd_raw.go —— raw 逃生门、schema 自描述与 version。
package cli

import (
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	"github.com/pyichiban/chatgpt-cli/internal/channel"
	pcli "github.com/wild-work3/ww3-protocol/cli"
)

func registerRaw(app *pcli.App, reg map[string]handler) {
	{
		c := app.Cmd("raw", "直调上游接口（逃生门；路径可带或不带前导 /）")
		method := c.Str("method", "GET", "GET|POST|DELETE")
		path := c.Str("path", "", "接口路径，如 /backend-api/me")
		body := c.Str("body", "", "请求 JSON 体；\"-\" 读 stdin")
		raw := c.Bool("raw", false, "打印原始响应体（不解析 JSON）")
		cf := addCommon(c)
		reg["raw"] = func(*pcli.Command) int { return runRaw(*method, *path, *body, *raw, cf) }
	}
	{
		_ = app.Cmd("schema", "输出本 CLI 的机器可读契约（命令/事件/退出码）")
		reg["schema"] = func(*pcli.Command) int { return runSchema() }
	}
	{
		_ = app.Cmd("version", "版本信息")
		reg["version"] = func(*pcli.Command) int { return runVersion() }
	}
}

func runRaw(method, path, body string, rawOut bool, cf *common) int {
	e := newEnv(cf)
	_, c, err := e.client(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	defer c.Close()
	m := strings.ToUpper(method)
	if m != "GET" && m != "POST" && m != "DELETE" {
		err := cgpt.NewErr(cgpt.CUsage, "--method 只支持 GET|POST|DELETE")
		e.fail(err)
		return code(err)
	}
	p := strings.TrimSpace(path)
	if p == "" {
		err := cgpt.NewErr(cgpt.CUsage, "缺少 --path")
		e.fail(err)
		return code(err)
	}
	// git-bash MSYS 会把 /xxx 换成盘符路径：按已知前缀自愈
	for _, pre := range []string{"/backend-api/", "/backend-anon/", "/api/", "/ces/"} {
		if i := strings.Index(p, pre); i > 0 {
			p = p[i:]
			break
		}
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	var bs []byte
	if body != "" {
		if body == "-" {
			b, rerr := readStdinBytes()
			if rerr != nil {
				e.fail(cgpt.NewErr(cgpt.CUsage, "读 stdin 失败: %v", rerr))
				return 2
			}
			bs = b
		} else {
			bs = []byte(body)
		}
		var v any
		if err := json.Unmarshal(bs, &v); err != nil {
			e.fail(cgpt.NewErr(cgpt.CUsage, "--body 不是合法 JSON: %v", err))
			return 2
		}
	}
	st, resp, derr := c.T.Do(m, p, bs, nil)
	if derr != nil {
		e.fail(cgpt.NewErr(cgpt.CUpstream, "请求失败: %v", derr))
		return 1
	}
	if st >= 400 {
		serr := cgpt.StatusError(m, p, st, resp)
		e.fail(serr)
		return code(serr)
	}
	if rawOut {
		e.result("raw", map[string]any{"status": st, "body": string(resp)})
		return 0
	}
	var v any
	if err := json.Unmarshal(resp, &v); err != nil {
		e.result("raw", map[string]any{"status": st, "body": string(resp)})
		return 0
	}
	e.result("raw", map[string]any{"status": st, "json": v})
	return 0
}

func runVersion() int {
	e := &env{ctx: mainCtx, start: time.Now(), out: json.NewEncoder(os.Stdout)}
	e.out.SetEscapeHTML(false)
	e.result("version", map[string]any{
		"version": VERSION, "go": runtime.Version(),
		"channel_id": channel.ID, "tls_profile": cgpt.DefaultTLSProfile,
		"identity": cgpt.DefaultIdentity,
	})
	return 0
}

func runSchema() int {
	e := &env{ctx: mainCtx, start: time.Now(), out: json.NewEncoder(os.Stdout)}
	e.out.SetEscapeHTML(false)
	e.result("schema", map[string]any{
		"version":  VERSION,
		"protocol": "ww3-plugin-cli/1 + glm2cli 事件契约（v:1）",
		"commands": []string{
			// 契约命令（PLUGIN_CLI §2）
			"call", "manifest", "ping",
			// 契约可选能力命令（§2.1）
			"images", "systemone",
			// chatgpt 便利命令
			"chat", "models", "user", "quota", "accounts", "auth", "login", "stats",
			"conv-list", "conv-show", "conv-history", "conv-rename", "conv-delete", "conv-stop",
			"verify", "raw", "schema", "version",
		},
		"events": []string{"meta", "text", "reasoning", "image", "item", "result", "done", "warn", "error"},
		"exit_codes": map[string]int{
			"ok": 0, "upstream_error": 1, "usage_error": 2, "auth_error": 3,
			"transient_rejection": 4, "stream_truncated": 5, "rate_limited": 6, "not_proven": 7,
		},
		"retryable":  []string{"transient_rejection", "stream_truncated", "rate_limited"},
		"channel_id": channel.ID,
		"abilities": map[string]any{
			"anon": map[string]any{
				"trigger": "不提供 --auth（或 --auth 空串）即匿名",
				"chat":    true, "search": true, "image": false, "image_ref": false,
				"models": []string{"gpt-6", "gpt-6-mini"},
				"limits": "单条约 24K token 或 122.9K 字符（双上限）；token 一次性，复用即 403",
			},
			"web": map[string]any{
				"trigger": "--auth <凭据标识>（或 --auth auto 自动挑第一条未过期）",
				"chat":    true, "search": true, "image": true, "image_ref": true,
				"multi_turn": true, "conv_manage": true, "thinking": true,
				"limits": "free 号 reason 档位 15 次/窗口；image_gen 6 次/日；file_upload 6 次/日",
			},
		},
		// 思考档位（W3-32 统一契约）：--effort off|auto|on，语义是 hint 级
		"thinking": map[string]any{
			"contract":  "--effort <档位>；off 是所有渠道的通用值，auto|on 是本渠道特定枚举",
			"efforts":   []string{cgpt.EffortOff, cgpt.EffortAuto, cgpt.EffortOn},
			"default":   cgpt.EffortAuto,
			"semantics": "hint 级：off 不保证上游不思考，on 不保证上游一定返回 CoT（实际看 result.thought 与 turn_use_case）",
			"trigger": []string{
				"CLI: chat --effort on（缺省 auto）",
				"IPC: chat.generate 的 reasoning_effort（thinking:true 等同 on；:think 后缀也认）",
				"模型名后缀: chatgpt/gpt-6:think",
			},
			"mechanism":        "只有 on 才发 system_hints:[\"reason\"] 双写（顶层 + messages[0].metadata）；model 保持 auto",
			"upstream":         "自动路由到 gpt-6-t-mini，turn_use_case 变 thinking，cot_version v5，上下文 262144（非思考 34834）",
			"evidence":         "server_ste_metadata.turn_use_case == thinking 且 model_slug == gpt-6-t-mini",
			"cost":             "首字 8~22 秒（实测 7817/21635ms vs 非思考 3607ms）；消耗 reason 额度（free 号 15~16 次/窗口）",
			"output":           "有思考就发 reasoning 事件（无渠道级开关）；result 带 effort/thought/turn_use_case/cot_version/reasoning_chars/reasoning_titles/reasoning_recap",
			"titles":           "上游 thoughts[] 每段有 summary（短标题）与 content（正文），只取 content 才是思考内容",
			"no_recap_in_body": "reasoning_recap（\"Worked for 49s\"）是耗时摘要，不归入思考正文",
		},
		// 缓存与升级预警是 m04639 #3/#6 的两项机制，全部在 <data>/cache/ 下
		"cache": map[string]any{
			"dir":      "<data>/cache/",
			"home":     "home.json（data-build + script src，TTL 30 分钟）",
			"token":    "sentinel-<账号|anon>.json（预取 token，一次性消费、最大 120 秒）",
			"print":    "fingerprint-<账号|anon>.json（升级预警基线）",
			"prefetch": "对话请求发出后并行预取下一轮 token（复刻真实网页行为）；--prefetch=false 关闭",
			"disable":  "--no-cache 关闭全部磁盘缓存",
		},
		"drift_guard": map[string]any{
			"when":  "每轮 sentinel 末尾（零额外请求）；verify 命令可单独跑；images 在上传参考图之前会先跑一次 EnsureFresh",
			"watch": []string{"dx_unknown", "prepare_keys", "finalize_keys", "so_present", "difficulty 位宽", "data_build"},
			"levels": map[string]string{
				"fatal": "dx 出现 Go VM 不认识的 opcode → 一定算错 token，直接拒发",
				"block": "响应键集合 / so 块 / 难度位宽变了 → 拒发（--allow-drift 可放行）",
				"warn":  "仅 data-build 变（前端发版，通常无害）→ 只记录",
			},
			"fail_closed": "命中 block/fatal 时不落盘新基线（否则第二次就看不到漂移），每次都拦",
			"cron":        "chatgpt verify --offline（零请求，只判快照新鲜度）/ chatgpt verify（真跑一遍，零配额）",
		},
		"ipc_methods": "见 `chatgpt manifest` 的 capabilities",
		"gaps": []string{
			"不支持工具调用（上游 tool 走模型自主判断，客户端不能声明）",
			"没有 conv-read（chatgpt 无「标记已读」概念）",
			"没有 agents（chatgpt 无智能体）",
			"systemone.decide 未实现（not_supported）",
			"无 token 用量（上游不给），只有 limits_progress 额度计数",
			"生图不接受 size/aspect_ratio（上游不收，只能在 prompt 里描述）",
			"匿名通道不能生图（上游明确要求先登录）",
			"思考正文（thoughts[].content）只在 --effort on 且上游真的思考时出现；免费号拿不到 low/high 多档（settings 里只有 instant，11 个模型的 thinking_efforts 均为 []）",
			"search + think 同时开启的组合值 [\"search\",\"reason\"] 未经抓包验证（各自单独验证过）",
			"--effort off 无法强制上游不思考：本渠道没有真正的关闭手段（hint 级语义，实测 --effort on 也有 2/4 次上游自决不思考）",
		},
		"quirks": []string{
			"每轮对话前必须重走 sentinel 五步（token 一次性 + conduit 60s TTL）；靠首页缓存 + token 预取把首字延迟从 3~6 秒降到接近 0",
			"图片产物是 sediment://file_… 指针，不是 http URL（两步换真 URL，签名会过期）",
			"conv-stop 用 conversation_id 不是 message_id，且需当轮 conduit",
			"续期只靠 GET /api/auth/session（业务请求不续期），无 refresh_token",
			"chat.generate 的 messages 只放当前这一条 user 消息，历史由上游按 conversation_id + parent_message_id 自己拼",
			"续轮不给 parent_message_id 时会自动回查会话详情取 current_node（零配额，parent_auto:true）；查询失败降级为 client-created-root 并发 warn",
			"思考模式不是改 model：model 始终 auto，靠 system_hints:[\"reason\"] 让上游路由到 gpt-6-t-mini",
			"思考是 hint 级语义：--effort on 不保证上游一定返回 CoT（实测 4 次 on 有 2 次是 turn_use_case=text），--effort off 也不保证一定无 CoT；以 result.thought 与 turn_use_case 为准",
		},
	})
	return 0
}
