// register.go —— 命令注册总表（Main 一次性装配）。
package cli

import pcli "github.com/wild-work3/ww3-protocol/cli"

func registerAll(app *pcli.App) map[string]handler {
	reg := map[string]handler{}
	registerChannel(app, reg)
	registerServe(app, reg)
	registerChat(app, reg)
	registerConv(app, reg)
	registerInfo(app, reg)
	registerRaw(app, reg)
	registerVerify(app, reg)
	return reg
}
