// chatgpt 是 chatgpt.com 逆向通道的 CLI，同时是 ww3 的渠道插件（plugin id: chatgpt）。
//
// 两种用法：
//
//	chatgpt chat --prompt "你好"                 # 独立 CLI（JSONL 事件流走 stdout）
//	chatgpt call --data <插件目录>               # ww3 core 的调用形态（stdin 一帧 invoke）
//
// 命令表见 `chatgpt --help` 或 `chatgpt schema`。
package main

import (
	"os"

	"github.com/pyichiban/chatgpt-cli/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
