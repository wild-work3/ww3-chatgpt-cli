// helpers.go —— images 命令与 IPC 结果处理的小工具（与 glm2cli 的 cmd_chat.go 尾部同构）。
package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/wild-work3/ww3-protocol/jsonl"
)

// extMime 仅认证据充分的扩展名，推不出报错（W3-07 不猜）。
func extMime(path string) (string, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png", nil
	case ".jpg", ".jpeg":
		return "image/jpeg", nil
	case ".webp":
		return "image/webp", nil
	case ".gif":
		return "image/gif", nil
	case ".bmp":
		return "image/bmp", nil
	}
	return "", fmt.Errorf("无法从扩展名推断 MIME（%s）：只支持 png/jpg/jpeg/webp/gif/bmp", filepath.Base(path))
}

var dataURIRe = regexp.MustCompile(`(?s)^data:([^;]+);base64,(.+)$`)

func parseDataURI(s string) (mime, payload string, err error) {
	m := dataURIRe.FindStringSubmatch(s)
	if m == nil {
		return "", "", fmt.Errorf("--ref data URI 格式非法（应为 data:<mime>;base64,<payload>）")
	}
	return m[1], m[2], nil
}

func configBytes(cfg string) ([]byte, error) {
	if len(cfg) > 1 && cfg[0] == '@' {
		return os.ReadFile(cfg[1:])
	}
	return []byte(cfg), nil
}

func msgOK(m *jsonl.Msg) bool { return m.OK != nil && *m.OK }

func printErrObj(e *jsonl.ErrObj) {
	if e == nil {
		fmt.Fprintln(os.Stderr, "chatgpt: 调用失败")
		return
	}
	fmt.Fprintf(os.Stderr, "chatgpt: [%s/%s] %s\n", e.Kind, e.Scope, e.Message)
	if e.Cause != "" {
		fmt.Fprintf(os.Stderr, "  cause: %s\n", e.Cause)
	}
}

func writePretty(raw json.RawMessage) int {
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err == nil {
		fmt.Println(buf.String())
	} else {
		fmt.Println(string(raw))
	}
	return 0
}

func truncStr(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// saveEntry 把一张产物落盘（b64_json 直接解码；url 走 http 下载）。
func saveEntry(dir string, created int64, i int, it *imageEntry) (string, error) {
	var raw []byte
	switch {
	case it.B64 != "":
		b, err := base64.StdEncoding.DecodeString(it.B64)
		if err != nil {
			return "", err
		}
		raw = b
	case it.URL != "" && strings.HasPrefix(it.URL, "http"):
		resp, err := imgDL.Get(it.URL)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("下载 %s: HTTP %d", it.URL, resp.StatusCode)
		}
		if raw, err = io.ReadAll(io.LimitReader(resp.Body, 64<<20)); err != nil {
			return "", err
		}
	case it.URL != "":
		// chatgpt 的 url 形态是 sediment:// 指针，不能直接当 URL 下载
		return "", fmt.Errorf("产物是上游指针 %s，不是 http URL：请用 --format b64_json 让插件换真图", it.URL)
	default:
		return "", fmt.Errorf("产物既无 url 也无 b64_json")
	}
	ext := mimeExtStr(it.MimeType, raw)
	name := fmt.Sprintf("%d-%d%s", created, i, ext)
	return filepath.Join(dir, name), os.WriteFile(filepath.Join(dir, name), raw, 0o644)
}

var imgDL = &http.Client{Timeout: 120 * time.Second}

// mimeExtStr 从 mime 或魔数推扩展名。
func mimeExtStr(mime string, raw []byte) string {
	switch strings.ToLower(mime) {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "image/bmp":
		return ".bmp"
	}
	if len(raw) >= 3 && raw[0] == 0xFF && raw[1] == 0xD8 {
		return ".jpg"
	}
	if len(raw) >= 4 && string(raw[:4]) == "\x89PNG" {
		return ".png"
	}
	return ".png"
}
