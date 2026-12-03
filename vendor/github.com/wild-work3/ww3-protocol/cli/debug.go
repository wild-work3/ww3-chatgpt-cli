package cli

// debug.go 调试日志开关（W3-84）：`--debug` / `WW3_DEBUG=1`，一次开启、全链透传。
//
// 与 trace.go 的分工：
//   - `--trace`（W3-59）落**完整报文**（含头信息与正文），用于复盘单个具体请求，
//     体积大、含明文凭据，属临时排障工具；
//   - `--debug`（本文件）只**提高日志级别**，写判定与耗时（路由/换号/降级原因、
//     上游状态码、首字节与总耗时、重试次数、错误分类），不落正文与凭据，
//     因此可以建议终端用户长时间开着、出问题时把日志回传作者。
//
// 两个开关相互独立，可同时开。透传方式与 trace 完全一致（写环境变量 + 逐层显式带上），
// 这样插件内部 spawn 的 `call` 子进程也能看到——否则「全链生效」只是一句空话。
//
// 与 trace 一样，契约只约定**透传**，不约定插件拿它做什么：不认识的插件忽略即可。
// 但入口进程（gateway）与中间层（core）的透传是硬要求。

import "os"

// debugOn 进程级开关（初值读环境变量；`--debug` / SetDebug 可再次打开）。
var debugOn = os.Getenv("WW3_DEBUG") == "1" || os.Getenv("WW3_DEBUG") == "true"

// DebugEnabled 当前进程是否开启调试日志级别。
func DebugEnabled() bool { return debugOn }

// SetDebug 运行时开关（`--debug` 用；同时导出 WW3_DEBUG 让子进程继承）。
//
// 为什么不复用 SetTrace：两者的日志量与敏感度差一个数量级。用同一个变量会让
// 「只想要详细日志」的用户被迫打开明文报文落盘，那正是用户不该被要求做的事。
func SetDebug(on bool) {
	debugOn = on
	if on {
		_ = os.Setenv("WW3_DEBUG", "1")
	} else {
		_ = os.Unsetenv("WW3_DEBUG")
	}
}

// Debugf 在调试开启时写一条 DEBUG 级日志；未开启时直接返回（nil 接收者也安全）。
//
// 这是给各组件用的便捷入口：不需要自己判 DebugEnabled 再分支。
func (l *Logger) DebugfIf(format string, a ...any) {
	if !debugOn {
		return
	}
	l.Debugf(format, a...)
}
