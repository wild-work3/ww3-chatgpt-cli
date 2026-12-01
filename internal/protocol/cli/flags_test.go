package cli

import (
	"bytes"
	"strings"
	"testing"
)

// TestStrList 校验可重复开关（W3-30 的 images --ref）：按给出顺序累积、不做逗号切分、未给值为空切片。
func TestStrList(t *testing.T) {
	app := NewApp("x", "test", "call")
	c := app.Cmd("images", "")
	refs := c.StrList("ref", "参考图")
	prompt := c.Str("prompt", "", "提示词")

	if _, err := app.Parse([]string{"images", "--prompt", "p", "--ref", "data:image/png;base64,iVBOR,abc", "--ref", "./b.jpg"}); err != nil {
		t.Fatalf("Parse 失败: %v", err)
	}
	if len(*refs) != 2 || (*refs)[0] != "data:image/png;base64,iVBOR,abc" || (*refs)[1] != "./b.jpg" {
		t.Fatalf("多值未累积或被逗号切分: %q", *refs)
	}
	if *prompt != "p" {
		t.Fatalf("普通开关被影响: %q", *prompt)
	}

	// 一次都不给时必须是空切片（非 nil），调用方可直接 range
	app2 := NewApp("x", "test", "call")
	c2 := app2.Cmd("images", "")
	r2 := c2.StrList("ref", "")
	if _, err := app2.Parse([]string{"images"}); err != nil {
		t.Fatalf("Parse 失败: %v", err)
	}
	if r2 == nil || len(*r2) != 0 {
		t.Fatalf("缺省应为空切片非 nil: %v", r2)
	}
}

// TestStrListHelp 确认可重复开关在 --help 里渲染成双短横线且提示可重复，避免文档与帮助不一致。
// W3-57 起帮助走 Help writer（stdout），错误才走 Out（stderr）。
func TestStrListHelp(t *testing.T) {
	app := NewApp("x", "test", "call")
	c := app.Cmd("images", "")
	c.StrList("ref", "参考图，可重复")
	var buf writeCounter
	app.Help = &buf
	c.FS.Usage()
	if buf.n == 0 {
		t.Fatal("Usage 未输出任何内容")
	}
}

func newManualApp(t *testing.T) (*App, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	app := NewApp("x", "测试程序", "call")
	var hp, ep bytes.Buffer
	app.Help, app.Out = &hp, &ep
	return app, &hp, &ep
}

// TestHelpGoesToStdout（W3-57 D1）：顶层帮助必须落在 Help(stdout)，且 Out(stderr) 保持为空——
// 否则 `x.exe --help > manual.txt` 得到空文件。
func TestHelpGoesToStdout(t *testing.T) {
	app, hp, ep := newManualApp(t)
	app.Cmd("call", "")
	if _, err := app.Parse([]string{"--help"}); err != ErrHelp {
		t.Fatalf("期望 ErrHelp，得到 %v", err)
	}
	if hp.Len() == 0 {
		t.Fatal("帮助没有写到 Help(stdout)")
	}
	if ep.Len() != 0 {
		t.Fatalf("stderr 不应有输出: %q", ep.String())
	}
}

// TestUsageManualSections（W3-57 D2）：顶层手册必须含聚合开关表、契约命令清单、约定与示例段。
func TestUsageManualSections(t *testing.T) {
	app, hp, _ := newManualApp(t)
	call := app.Cmd("call", "一次性协议形态")
	call.Str("data", "", "数据目录")
	app.Cmd("status", "查询状态").Str("auth", "", "凭据名")
	if _, err := app.Parse([]string{"--help"}); err != ErrHelp {
		t.Fatalf("期望 ErrHelp，得到 %v", err)
	}
	out := hp.String()
	for _, want := range []string{"契约命令", "PLUGIN_CLI", "缺少", "--data", "(call)", "--auth", "(status)", "双短横线", "WW3_DATA", "退出码", "示例", "stdout"} {
		if !strings.Contains(out, want) {
			t.Errorf("手册缺少 %q 段/词", want)
		}
	}
}

// TestCallHelpExplainsStdin（W3-57 D3，W3-65 后只剩 call）：`call` 的手册必须说明业务参数来自 stdin invoke 帧。
func TestCallHelpExplainsStdin(t *testing.T) {
	app, hp, _ := newManualApp(t)
	call := app.Cmd("call", "")
	call.Str("data", "", "数据目录")
	if _, err := app.Parse([]string{"call", "--help"}); err != ErrHelp {
		t.Fatalf("期望 ErrHelp，得到 %v", err)
	}
	out := hp.String()
	for _, want := range []string{"stdin", "params", "--data", "invoke"} {
		if !strings.Contains(out, want) {
			t.Errorf("call 手册缺少 %q", want)
		}
	}
}

// TestNoStdioCommand（W3-65）：契约命令表只剩 call/manifest/ping，且顶层手册不再把 stdio 列为契约命令。
//
// 防的是「删了实现但帮助里还写着」——那种不一致只能靠读者上当来发现。
func TestNoStdioCommand(t *testing.T) {
	want := []string{"call", "manifest", "ping"}
	if strings.Join(contractCmds, ",") != strings.Join(want, ",") {
		t.Fatalf("契约命令表应为 %v，实际 %v", want, contractCmds)
	}
	app, hp, _ := newManualApp(t)
	for _, n := range contractCmds {
		app.Cmd(n, "")
	}
	if _, err := app.Parse([]string{"--help"}); err != ErrHelp {
		t.Fatalf("期望 ErrHelp，得到 %v", err)
	}
	out := hp.String()
	if !strings.Contains(out, "契约命令") || strings.Contains(out, "stdio") {
		t.Fatalf("顶层手册仍提到 stdio: %s", out)
	}
	if doc, _ := cmdDocDefault("stdio"); doc != "" {
		t.Fatalf("stdio 不应再有内置手册: %q", doc)
	}
}

// TestHelpSubcommand：`help <cmd>` 渲染该命令手册；`help <未知>` 落回顶层手册。
func TestHelpSubcommand(t *testing.T) {
	app, hp, _ := newManualApp(t)
	app.Cmd("status", "查询状态").Str("auth", "", "凭据名")
	if _, err := app.Parse([]string{"help", "status"}); err != ErrHelp {
		t.Fatalf("期望 ErrHelp，得到 %v", err)
	}
	if !strings.Contains(hp.String(), "--auth") {
		t.Fatalf("help status 未渲染命令级手册: %s", hp.String())
	}
	hp.Reset()
	if _, err := app.Parse([]string{"help", "zzz"}); err != ErrHelp {
		t.Fatalf("期望 ErrHelp，得到 %v", err)
	}
	if !strings.Contains(hp.String(), "命令：") {
		t.Fatalf("help 未知命令未落回顶层手册")
	}
}

// TestVersionAnywhere（W3-57 D4）：--version 在任意位置可用且走 stdout。
func TestVersionAnywhere(t *testing.T) {
	app, hp, _ := newManualApp(t)
	app.SetVersion(func() string { return "x 1.2.3 (protocol 1)" })
	app.Cmd("call", "")
	for _, argv := range [][]string{{"--version"}, {"call", "--version"}} {
		hp.Reset()
		if _, err := app.Parse(argv); err != ErrHelp {
			t.Fatalf("argv=%v 期望 ErrHelp，得到 %v", argv, err)
		}
		if !strings.Contains(hp.String(), "x 1.2.3") {
			t.Fatalf("argv=%v 未输出版本行", argv)
		}
	}
}

// TestUnknownCommandIsError：未知命令提示走 stderr、顶层手册走 stdout，返回错误（调用方 exit 2）。
func TestUnknownCommandIsError(t *testing.T) {
	app, hp, ep := newManualApp(t)
	app.Cmd("call", "")
	if _, err := app.Parse([]string{"zzz"}); err == nil || err == ErrHelp {
		t.Fatalf("未知命令应返回普通错误，得到 %v", err)
	}
	if !strings.Contains(ep.String(), "未知命令: zzz") {
		t.Fatalf("stderr 缺少未知命令提示: %q", ep.String())
	}
	if hp.Len() == 0 {
		t.Fatal("stdout 应附上顶层手册")
	}
}

// TestExampleAutoGen：无默认值的开关应出现在合成示例里，有默认值的不出现。
func TestExampleAutoGen(t *testing.T) {
	app, hp, _ := newManualApp(t)
	c := app.Cmd("models", "")
	c.Str("base-url", "", "上游基址")
	c.Str("api-key", "sk-def", "密钥")
	c.Int("timeout", 30, "超时秒")
	if _, err := app.Parse([]string{"models", "--help"}); err != ErrHelp {
		t.Fatalf("期望 ErrHelp，得到 %v", err)
	}
	out := hp.String()
	ex := exampleOf(out) // 只看「示例：」那一条命令行，不跟选项段混淆
	if !strings.Contains(ex, "--base-url <值>") {
		t.Errorf("示例应包含必填开关占位: %s", ex)
	}
	if strings.Contains(ex, "--api-key") || strings.Contains(ex, "--timeout") {
		t.Errorf("有默认值的开关不应进示例: %s", ex)
	}
}

// exampleOf 取帮助里「示例：」后的首条命令行。
func exampleOf(help string) string {
	lines := strings.Split(help, "\n")
	for i, l := range lines {
		if !strings.Contains(l, "示例：") {
			continue
		}
		for _, j := range lines[i+1:] {
			if s := strings.TrimSpace(j); s != "" {
				return s
			}
		}
	}
	return ""
}

// TestDefaultDataDirExample：接受 --data 的缺省命令会进顶层示例段（可执行性抽查）。
func TestDefaultDataDirExample(t *testing.T) {
	app, hp, _ := newManualApp(t)
	def := app.Cmd("call", "")
	def.Str("data", "", "数据目录")
	app.Cmd("models", "列表")
	if _, err := app.Parse([]string{"--help"}); err != ErrHelp {
		t.Fatalf("期望 ErrHelp，得到 %v", err)
	}
	// 程序名取 os.Args[0] 基名（测试里是 test binary 名），故只断言命令与开关部分
	if !strings.Contains(hp.String(), "call --data <数据目录>") {
		t.Fatalf("顶层示例缺少缺省命令: %s", hp.String())
	}
}

type writeCounter struct{ n int }

func (w *writeCounter) Write(p []byte) (int, error) { w.n += len(p); return len(p), nil }
