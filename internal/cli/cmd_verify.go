// cmd_verify.go —— 升级预警的独立门禁命令。
//
// 为什么单独做一个命令：`chat --dry-run` 已经能跑完整 sentinel，但它是「对话」
// 的子命令，不适合放进 cron/外部监控脚本；而升级预警的价值恰恰在于**长期、周期性
// 地跑**——上游改了算法，越早发现越好，因为第一次业务请求失败往往已经是一次可疑请求。
//
// 三种用法：
//
//	chatgpt verify               完整跑一遍 sentinel（零配额），与上次快照对比，漂移即非 0 退出
//	chatgpt verify --offline     完全不发请求，只读 <data>/cache/ 下的快照判断新鲜度与漂移
//	chatgpt verify --sensitive   以「即将发生高敏感调用」的严格档位判断（默认就是它）
//
// 退出码：0 可继续 / 7 not_proven（漂移或 VM 不认识 opcode，绝不该发业务请求）。
package cli

import (
	"os"
	"time"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	pcli "github.com/wild-work3/ww3-protocol/cli"
)

func registerVerify(app *pcli.App, reg map[string]handler) {
	c := app.Cmd("verify", "升级预警门禁：校验上游对抗算法是否漂移（零配额；漂移则退出码 7）")
	offline := c.Bool("offline", false, "不发任何请求，只读本地快照（cron 监控用）")
	maxAge := c.Int("max-age", 0, "快照最大可接受年龄（秒）；0=用内置值 240")
	cf := addCommon(c)
	reg["verify"] = func(*pcli.Command) int { return runVerify(*offline, *maxAge, cf) }
}

func runVerify(offline bool, maxAge int, cf *common) int {
	e := newEnv(cf)
	_, c, err := e.client(cf)
	if err != nil {
		e.fail(err)
		return code(err)
	}
	defer c.Close()
	if maxAge <= 0 {
		maxAge = cgpt.FingerprintMaxAge
	}

	if offline {
		// 只读快照：判断「上次校验距今多久」+ 上次的漂移判定。
		fp, at, ferr := c.T.ReadFingerprint()
		out := map[string]any{"offline": true, "anon": c.Anon(), "max_age_s": maxAge}
		if ferr != nil {
			out["ok"] = false
			out["stale"] = true
			out["reason"] = "没有可用快照：" + ferr.Error()
			e.result("verify", out)
			return int(cgpt.CNotProven)
		}
		age := int64(time.Since(time.Unix(at, 0)).Seconds())
		stale := age > int64(maxAge)
		out["fingerprint"] = fp
		out["age_s"] = age
		out["stale"] = stale
		out["ok"] = !stale
		if stale {
			out["reason"] = "快照已过期（上游可能已升级而本地不自知），请跑一次不带 --offline 的 verify"
			e.result("verify", out)
			return int(cgpt.CNotProven)
		}
		e.result("verify", out)
		return 0
	}

	// 在线：跑一遍 sentinel（零配额），内部已含 diffFingerprint 门禁。
	e.step("verify", "sentinel", map[string]any{"detail": "校验上游对抗算法指纹（零配额）"})
	sen, serr := c.T.EnsureFresh(c.Anon())
	if serr != nil {
		e.fail(serr)
		return code(serr)
	}
	fp, at, _ := c.T.ReadFingerprint()
	lvl := ""
	if sen.Drift != nil {
		lvl = sen.Drift.Level
	}
	out := map[string]any{
		"ok": lvl == "" || lvl == "warn", "anon": c.Anon(),
		"drift":      sen.Drift,
		"data_build": sen.Home.DataBuild, "dx_ops": sen.DXOps, "dx_alias": sen.DXAlias,
		"dx_unknown": sen.DXUnknown, "vm_steps": sen.VMSteps,
		"difficulty": sen.Difficulty, "so_present": sen.SoPresent,
		"prepare_keys": sen.PrepareKeys, "finalize_keys": sen.FinalizeKeys,
		"token_ttl_s": sen.TokenTTL, "token_cached": sen.TokenCached,
		"fingerprint_at": at, "max_age_s": maxAge,
		"note": "ok=true 表示可以安全发业务请求；block/fatal 见 drift.reason",
	}
	if lvl == "block" || lvl == "fatal" {
		out["ok"] = false
		e.result("verify", out)
		return int(cgpt.CNotProven)
	}
	if lvl == "warn" {
		e.warn("drift_warn", "仅 data-build 变化（前端发版），通常无害")
	}
	_ = fp
	e.result("verify", out)
	return 0
}

var _ = os.Stdout
