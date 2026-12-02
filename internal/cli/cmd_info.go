// cmd_info.go —— 账号与信息类命令（models / accounts / auth / login / user / quota / stats）。
//
// 与 glm2cli 的命令名逐条对齐，差异只有三处：
//   - 没有 `agents`（chatgpt 无智能体概念，模型 slug 就是唯一选择）；
//   - 多一个 `quota`（零配额查额度，走 conversation/init 的 limits_progress）；
//   - `login` 的 form 范式要两个字段（cookie + access_token），不是单一 refresh_token。
package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	"github.com/pyichiban/chatgpt-cli/internal/channel"
	pcli "github.com/wild-work3/ww3-protocol/cli"
	"github.com/wild-work3/ww3-protocol/jsonl"
	"github.com/wild-work3/ww3-protocol/plugin"
)

func registerInfo(app *pcli.App, reg map[string]handler) {
	{
		c := app.Cmd("models", "模型清单（走 models.list；--list 只打 slug）")
		list := c.Bool("list", false, "只打印 slug（一行一个）")
		cf := addCommon(c)
		reg["models"] = func(*pcli.Command) int { return runModels(*list, cf) }
	}
	{
		c := app.Cmd("user", "当前账号信息（GET /backend-api/me，零配额）")
		cf := addCommon(c)
		reg["user"] = func(*pcli.Command) int { return runUser(cf) }
	}
	{
		c := app.Cmd("quota", "额度与限流（wham/usage + limits_progress，均零配额）")
		cf := addCommon(c)
		reg["quota"] = func(*pcli.Command) int { return runQuota(cf) }
	}
	{
		c := app.Cmd("accounts", "列举本地凭据（离线）；--remove 删除")
		remove := c.Bool("remove", false, "删除凭据（配 --auth <凭据标识>）")
		cf := addCommon(c) // --auth 由 addCommon 提供，勿重复注册
		reg["accounts"] = func(*pcli.Command) int { return runAccounts(*remove, *cf.auth, cf) }
	}
	{
		c := app.Cmd("auth", "凭据状态与续期（--refresh 强制续期并落盘）")
		refresh := c.Bool("refresh", false, "立即续期（web 会话走 /api/auth/session；oauth 走 oauth/token）")
		cf := addCommon(c)
		reg["auth"] = func(*pcli.Command) int { return runAuth(*refresh, cf) }
	}
	{
		c := app.Cmd("login", "导入浏览器凭据（DevTools 的 Cookie + Authorization）")
		cookie := c.Str("cookie", "", "整条 Cookie 头；@file 从文件读")
		token := c.Str("access-token", "", "Authorization: Bearer 后的 JWT；可留空")
		name := c.Str("name", "", "凭据标识（缺省 chatgpt-<account_id 哈希>）")
		cf := addCommon(c)
		reg["login"] = func(*pcli.Command) int { return runLogin(*cookie, *token, *name, cf) }
	}
	{
		c := app.Cmd("stats", "本地统计流水（stat/stats.jsonl 汇总）")
		days := c.Int("days", 7, "统计最近多少天")
		cf := addCommon(c)
		reg["stats"] = func(*pcli.Command) int { return runStats(*days, cf) }
	}
}

// viaIPC 用 spawn 自身 call 的方式调一个控制面方法（PLUGIN_CLI §4：便利命令一律走真实 IPC）。
func viaIPC(cf *common, method string, params map[string]any) (jsonl.Msg, error) {
	dataDir := pcli.ResolveData(*cf.data)
	exe, err := os.Executable()
	if err != nil {
		return jsonl.Msg{}, err
	}
	spec := plugin.Spec{Exe: exe, Args: []string{"call", "--data", dataDir}}
	return plugin.RunOnce(mainCtx, spec, method, params, nil)
}

func runModels(list bool, cf *common) int {
	e := newEnv(cf)
	params := map[string]any{}
	if *cf.auth != "" {
		params["uid"] = *cf.auth
	}
	msg, err := viaIPC(cf, "models.list", params)
	if err != nil {
		e.fail(cgpt.NewErr(cgpt.CUpstream, "调 models.list 失败: %v", err))
		return 1
	}
	if !msgOK(&msg) {
		printErrObj(msg.Error)
		return 1
	}
	if list {
		var res struct {
			Models []struct {
				ID string `json:"id"`
			} `json:"models"`
		}
		if json.Unmarshal(msg.Result, &res) == nil {
			for _, m := range res.Models {
				fmt.Println(m.ID)
			}
			return 0
		}
	}
	return writePretty(msg.Result)
}

func runUser(cf *common) int {
	e := newEnv(cf)
	_, c, err := e.client(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	defer c.Close()
	if c.Anon() {
		err := cgpt.NewErr(cgpt.CAuth, "匿名通道没有账号信息（无登录）")
		e.fail(err)
		return code(err)
	}
	u, uerr := c.T.Me()
	if uerr != nil {
		e.fail(uerr)
		return code(uerr)
	}
	cred := c.Cred
	e.result("user", map[string]any{
		"email": u.Email, "name": u.Name, "user_id": u.ID, "account_id": cred.AccountID,
		"plan_type": cred.PlanType, "credential_kind": cred.CredKind(),
		"access_expires_at": expText(cred.ExpiresAt), "auth_file": cred.Name,
		"device_id": cred.DeviceID, "cookie_count": len(cred.Cookies),
	})
	return 0
}

func runQuota(cf *common) int {
	e := newEnv(cf)
	_, c, err := e.client(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	defer c.Close()
	out := map[string]any{"anon": c.Anon()}
	if !c.Anon() {
		if u, uerr := c.T.WhamUsage(); uerr == nil {
			out["usage"] = u
		} else {
			e.warn("usage_failed", "读 wham/usage 失败: "+uerr.Error())
		}
	}
	if lim, lerr := c.T.Limits(); lerr == nil {
		out["limits"] = lim
	} else {
		e.warn("limits_failed", "读 limits_progress 失败: "+lerr.Error())
	}
	out["note"] = "chatgpt 上游不给 token 用量，只有额度计数；limits 里的 reset_after 是重置时刻"
	e.result("quota", out)
	return 0
}

func runAccounts(remove bool, auth string, cf *common) int {
	e := newEnv(cf)
	ch, err := e.open(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	_ = ch
	if remove {
		if auth == "" {
			err := cgpt.NewErr(cgpt.CUsage, "--remove 需要 --auth <凭据标识>")
			e.fail(err)
			return code(err)
		}
		if derr := ch.Store().Delete(auth); derr != nil {
			e.fail(derr)
			return code(derr)
		}
		e.result("accounts", map[string]any{"removed": auth})
		return 0
	}
	entries, bad, lerr := ch.Store().List()
	if lerr != nil {
		e.fail(lerr)
		return code(lerr)
	}
	rows := make([]map[string]any, 0, len(entries))
	for _, it := range entries {
		status := "ok"
		if it.Cred.AccessExpired() {
			status = "session_dead"
		}
		rows = append(rows, map[string]any{
			"auth_file": it.Name, "uid": it.Cred.UserID, "nickname": it.Cred.Nickname,
			"account_id": it.Cred.AccountID, "kind": it.Cred.CredKind(), "status": status,
			"expires_at": expText(it.Cred.ExpiresAt), "access_token": mask(it.Cred.AccessToken),
		})
	}
	out := map[string]any{"accounts": rows, "count": len(rows)}
	if len(bad) > 0 {
		out["bad_files"] = bad
	}
	if len(rows) == 0 {
		out["note"] = "auths 目录为空：当前只能用匿名通道"
	}
	e.result("accounts", out)
	return 0
}

func runAuth(refresh bool, cf *common) int {
	e := newEnv(cf)
	_, c, err := e.client(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	defer c.Close()
	if c.Anon() {
		err := cgpt.NewErr(cgpt.CAuth, "匿名通道无需凭据（未给 --auth）")
		e.fail(err)
		return code(err)
	}
	if !refresh {
		cred := c.Cred
		e.result("auth", map[string]any{
			"ok": true, "auth_file": cred.Name, "kind": cred.CredKind(),
			"expires_at": expText(cred.ExpiresAt), "expired": cred.AccessExpired(),
			"has_refresh_token": cred.RefreshToken != "",
			"note":              "web 凭据靠 GET /api/auth/session 滑动续期（业务请求不续期）；加 --refresh 立即续期",
		})
		return 0
	}
	msg, ierr := viaIPC(cf, "accounts.refresh", map[string]any{"auth_file": c.Cred.Name})
	if ierr != nil {
		e.fail(cgpt.NewErr(cgpt.CUpstream, "调 accounts.refresh 失败: %v", ierr))
		return 1
	}
	if !msgOK(&msg) {
		printErrObj(msg.Error)
		return 1
	}
	return writePretty(msg.Result)
}

func runLogin(cookie, token, name string, cf *common) int {
	e := newEnv(cf)
	if strings.HasPrefix(cookie, "@") {
		b, err := os.ReadFile(cookie[1:])
		if err != nil {
			e.fail(cgpt.NewErr(cgpt.CUsage, "读 --cookie 文件失败: %v", err))
			return 2
		}
		cookie = strings.TrimSpace(string(b))
	}
	if cookie == "" {
		e.fail(cgpt.NewErr(cgpt.CUsage,
			"缺少 --cookie：在浏览器 DevTools 的任意 /backend-api 请求里复制整条 Cookie 头\n"+
				"（含 __Secure-next-auth.session-token.0/.1 两段），再用 --access-token 传 Authorization 后的 JWT"))
		return 2
	}
	ch, err := e.open(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	// 导入即校验：me 是零配额端点
	c, cerr := cgpt.Open(cgpt.Config{
		DataDir: ch.Data, BaseURL: *cf.base, Proxy: *cf.proxy, Profile: *cf.profile,
		Identity: *cf.identity, Insecure: *cf.insecure, Debug: *cf.debug, Timeout: 60,
	})
	if cerr != nil {
		e.fail(cerr)
		return code(cerr)
	}
	defer c.Close()
	cred, ierr := c.ImportWeb(cookie, token, name)
	if ierr != nil {
		e.fail(ierr)
		return code(ierr)
	}
	// 先挂载再验活（W3-75）：不挂就是匿名请求，上游回 ua- 会话，必报无效。
	c.ApplyCred(cred)
	if _, merr := c.T.Me(); merr != nil {
		e.fail(cgpt.NewErr(cgpt.CAuth, "凭据校验失败（GET /backend-api/me）: %v\n"+
			"常见原因：cookie 不完整、access_token 已过期、出口 IP 与签发时不同（cf_clearance 绑 IP）", merr))
		return int(cgpt.CAuth)
	}
	if serr := c.SaveCred(cred, cred.Name); serr != nil {
		e.fail(serr)
		return code(serr)
	}
	e.result("login", map[string]any{
		"ok": true, "auth_file": cred.Name, "uid": cred.UserID, "nickname": cred.Nickname,
		"account_id": cred.AccountID, "expires_at": expText(cred.ExpiresAt),
		"cookie_count": len(cred.Cookies), "path": filepath.Join(ch.Data, "auths", cred.Name+".json"),
	})
	return 0
}

func runStats(days int, cf *common) int {
	e := newEnv(cf)
	msg, err := viaIPC(cf, "stats.get", map[string]any{"days": days})
	if err != nil {
		e.fail(cgpt.NewErr(cgpt.CUpstream, "调 stats.get 失败: %v", err))
		return 1
	}
	if !msgOK(&msg) {
		printErrObj(msg.Error)
		return 1
	}
	return writePretty(msg.Result)
}

// 保证 channel 包被引用（ID 用于展示与 schema）。
var _ = channel.ID

// expText Unix 秒 → RFC3339；0 返回空串（未知）。
func expText(unix int64) string {
	if unix <= 0 {
		return ""
	}
	return time.Unix(unix, 0).UTC().Format(time.RFC3339)
}
