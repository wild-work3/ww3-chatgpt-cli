package channel

// images.generate —— PLUGIN_PROTOCOL §5.8.2 契约的 chatgpt 实现（控制面：不发事件帧，只写一帧 result）。
//
// 与 glm 的实现差异（chatgpt 的优势，**不需要拼版也不需要图床**）：
//
//	glm：多张参考图 → 客户端拼成一张 → 上传第三方图床 → 用公网 URL 调改图接口
//	     （因为 glm 的上传接口被 WAF 拦，只能绕）
//	chatgpt：每张参考图独立上传拿 file_id → 消息体里放 N 个 image_asset_pointer
//	         → 模型原生多图理解（实测 2 张图「把第一幅主角换成第二幅的人」成功）
//
// 无参考图 = 纯文生图（同 chat 通道说「画一张…」，但走 images.generate 是显式契约）。
// 产物是 sediment:// 指针，本插件负责换真 URL 并下载（两步，sig 有有效期不能缓存）。
//
// W3-07：参考图/图片 base64 绝不落日志，日志只允许张数/字节数/mime。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pyichiban/chatgpt-cli/internal/cgpt"
	"github.com/wild-work3/ww3-protocol/jsonl"
	"github.com/wild-work3/ww3-protocol/stat"
)

const maxImages = 4 // 单次期望张数上限（上游一次生成 1~2 张，多张靠多轮请求）

// imageRef 是 params.images 的一项（PLUGIN_PROTOCOL §5.8.2）。
type imageRef struct {
	B64JSON  string `json:"b64_json,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	URL      string `json:"url,omitempty"`
	Name     string `json:"name,omitempty"`
}

type imagesParams struct {
	Prompt         string          `json:"prompt"`
	N              int             `json:"n"`
	Size           string          `json:"size"`            // "WxH" | "auto"
	AspectRatio    string          `json:"aspect_ratio"`    // "w:h"，优先于 size
	ResponseFormat string          `json:"response_format"` // b64_json|url，缺省 b64_json
	Images         []imageRef      `json:"images"`          // 0~N 张参考图
	UID            string          `json:"uid"`
	Config         json.RawMessage `json:"config"`
}

// imageEntry 是 result.data 的一项（OpenAI 兼容形状）。
type imageEntry struct {
	URL           string `json:"url,omitempty"`
	B64JSON       string `json:"b64_json,omitempty"`
	MimeType      string `json:"mime_type,omitempty"`
	Width         int    `json:"width,omitempty"`
	Height        int    `json:"height,omitempty"`
	Index         int    `json:"index"`
	RevisedPrompt string `json:"revised_prompt,omitempty"`
	// Pointer 是上游原始指针（sediment://file_…），便于排障
	Pointer string `json:"asset_pointer,omitempty"`
}

// ImagesGenerate 处理 images.generate。
func (ch *Channel) ImagesGenerate(ctx context.Context, params jsonl.RawMessage) (jsonl.RawMessage, *jsonl.ErrObj) {
	start := time.Now()
	var p imagesParams
	if len(params) == 0 || !bytes.HasPrefix(bytes.TrimSpace(params), []byte("{")) {
		return nil, errf("bad_params", "request", "images.generate 参数必须是 JSON 对象")
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, errf("bad_params", "request", "images.generate 参数解析失败: %v", err)
	}
	if p.UID != "" {
		if p.UID == "auto" || p.UID == AnonymousUID || p.UID == RegionAnon || !convIDPattern.MatchString(p.UID) {
			return nil, errf("bad_params", "request", "uid 必须是明确的凭据文件名")
		}
		cred, err := ch.store.Load(p.UID)
		if err != nil {
			return nil, errf("not_found", "account", "指定凭据不存在或不可读取")
		}
		if cred.CredKind() == cgpt.CredNone {
			return nil, errf("session_dead", "account", "凭据无可用登录材料")
		}
	}
	prompt := strings.TrimSpace(p.Prompt)
	if prompt == "" {
		return nil, errf("bad_params", "request", "prompt 不能为空")
	}
	if p.N <= 0 {
		p.N = 1
	}
	if p.N > maxImages {
		return nil, errf("bad_params", "request", "n=%d 超过本渠道单次上限 %d", p.N, maxImages)
	}
	if p.ResponseFormat == "" {
		p.ResponseFormat = "b64_json"
	}
	if p.ResponseFormat != "b64_json" && p.ResponseFormat != "url" {
		return nil, errf("bad_params", "request", "response_format 只支持 b64_json|url")
	}
	// 尺寸：上游不收 size 参数，只能靠 prompt 描述（不臆造映射）
	note := ""
	if p.Size != "" && p.Size != "auto" {
		note = fmt.Sprintf("chatgpt 渠道不接受 size=%s，已忽略（请在 prompt 里描述尺寸/比例）", p.Size)
	}
	if p.AspectRatio != "" {
		note = fmt.Sprintf("chatgpt 渠道不接受 aspect_ratio=%s，已忽略（请在 prompt 里描述比例）", p.AspectRatio)
	}

	c, err := ch.Client(ctx, p.UID, p.Config)
	if err != nil {
		return nil, mapClientErr(err)
	}
	defer c.Close()
	if c.Anon() || (p.UID != "" && c.Cred.Name != p.UID) {
		return nil, errf("session_dead", "account", "凭据不可用，拒绝匿名回退")
	}

	// 0) 高敏感调用前置门禁：先把升级校验做完再碰任何业务接口。
	//    上传参考图会消耗 file_upload 配额（每日 6 次）且带设备指纹，
	//    若此时上游已升级对抗算法，upload 就已经是一次可疑请求。
	//    这里跑一遍 sentinel（零配额）并落盘 token，紧随其后的 Chat 直接消费。
	if _, serr := c.T.EnsureFresh(false); serr != nil {
		return nil, mapClientErr(serr)
	}

	// 1) 逐张上传参考图（每张独立 file_id，原生多图）
	var atts []cgpt.Attachment
	for i, r := range p.Images {
		tmp, errObj := materializeRef(ch.Data, i, r)
		if errObj != nil {
			return nil, errObj
		}
		up, uerr := c.T.UploadImage(tmp)
		_ = os.Remove(tmp)
		if uerr != nil {
			return nil, mapClientErr(uerr)
		}
		atts = append(atts, *up)
		ch.Record(stat.Record{Kind: "image", Account: p.UID, Model: ch.Prefix() + "image", OK: true,
			PromptTokens: -1, CompletionTokens: -1, TotalTokens: -1, CachedTokens: -1})
	}

	// 2) 发对话触发生图（n 张靠多次请求：上游一次只出一张）
	var entries []imageEntry
	convID, parentID := "", ""
	for i := 0; i < p.N; i++ {
		creq := &cgpt.ChatRequest{
			Prompt:         prompt,
			Model:          "auto",
			ConversationID: convID,
			ParentMsgID:    parentID,
			Attachments:    atts, // 每轮都带上参考图（上游不保存跨轮附件上下文）
		}
		res, cerr := c.T.Chat(ctx, creq, nil)
		if cerr != nil {
			return nil, mapClientErr(cerr)
		}
		if res.Turn == nil {
			return nil, errf("server", "channel", "上游未返回内容")
		}
		if convID == "" {
			convID = res.Turn.ConversationID
		}
		parentID = res.Turn.AssistantID
		if len(res.Turn.Images) == 0 {
			// 模型没画图（可能只回了文字）：如实报错，不伪造产物。
			// 三种情形必须分开，否则调用方无法判断该重试、该换号还是该换提示词：
			//   ① 额度耗尽（Free plan limit）→ rate_limited，等重置或换账号
			//   ② 内容策略拦截 → content_blocked，换提示词
			//   ③ 模型自主决定不画 → not_supported
			txt := cgpt.Trunc(res.Turn.Text, 200)
			low := strings.ToLower(res.Turn.Text)
			switch {
			case strings.Contains(low, "plan limit") || strings.Contains(low, "reached your limit") ||
				strings.Contains(low, "quota"):
				return nil, errf("rate_limited", "account", "上游生图额度已耗尽（等重置或换账号）：%s", txt)
			case strings.Contains(low, "content policies") || strings.Contains(low, "violate"):
				return nil, errf("content_blocked", "request", "上游内容策略拦截（换提示词重试）：%s", txt)
			}
			return nil, errf("not_supported", "channel", "上游未生成图片（模型回复：%s）", txt)
		}
		for _, img := range res.Turn.Images {
			e := imageEntry{
				MimeType: img.MimeType, Width: img.Width, Height: img.Height,
				Index: len(entries), Pointer: img.Pointer,
			}
			// 先把真字节拿回来（两步换真 URL）。无论 b64 还是 url 形态都要它：
			// b64 直接编，url 形态则靠它拿签名直链。
			body, name, signedURL, derr := c.T.DownloadImage(img.FileID, convID)
			if derr != nil {
				return nil, mapClientErr(derr)
			}
			if name == "" {
				name = img.FileID
			}
			if e.MimeType == "" {
				e.MimeType = mimeByExt(name)
			}
			if e.MimeType == "" {
				e.MimeType = mimeByMagic(body)
			}
			if p.ResponseFormat == "b64_json" {
				e.B64JSON = base64.StdEncoding.EncodeToString(body)
			} else {
				// url 形态：给**签名直链**（estuary/content?id=…&ts=…&sig=…），
				// 不能给 sediment:// 指针（那不是 URL，调用方无法直接 GET）。
				e.URL = signedURL
			}
			entries = append(entries, e)
		}
	}
	if note != "" {
		// note 通过 result.note 回给调用方（PLUGIN_PROTOCOL §5.8.2 允许插件说明降级）
	}
	out := map[string]any{
		"created":      time.Now().Unix(),
		"data":         entries,
		"aspect_ratio": "",
	}
	if note != "" {
		out["note"] = note
	}
	ch.Record(stat.Record{Kind: "image", Account: p.UID, Model: ch.Prefix() + "image", OK: true,
		TimeMs:       int(time.Since(start).Milliseconds()),
		PromptTokens: -1, CompletionTokens: -1, TotalTokens: -1, CachedTokens: -1})
	return mustJSON(out), nil
}

// materializeRef 把一帧参考图落成临时文件（url 下载 / b64_json 解码）。
//
// IPC 里绝不会出现本地路径（插件可能在另一台机器上被拉起），
// 所以这里只处理 url 与 b64_json 两种形态。
func materializeRef(dataDir string, i int, r imageRef) (string, *jsonl.ErrObj) {
	var body []byte
	switch {
	case r.B64JSON != "":
		d, err := base64.StdEncoding.DecodeString(r.B64JSON)
		if err != nil {
			return "", errf("image_invalid", "request", "参考图 %d base64 解码失败: %v", i+1, err)
		}
		body = d
	case r.URL != "":
		if strings.HasPrefix(r.URL, "data:") {
			d, err := decodeDataURI(r.URL)
			if err != nil {
				return "", errf("image_invalid", "request", "参考图 %d data URI 解析失败: %v", i+1, err)
			}
			body = d
		} else {
			// http(s)：由插件自己下载（不复用 Transport，参考图可能在任何站点）
			d, err := cgpt.HTTPGet(r.URL)
			if err != nil {
				return "", errf("image_invalid", "request", "参考图 %d 下载失败: %v", i+1, err)
			}
			body = d
		}
	default:
		return "", errf("bad_params", "request", "参考图 %d 缺少 b64_json/url", i+1)
	}
	dir := filepath.Join(dataDir, "tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", errf("bad_params", "request", "创建临时目录失败: %v", err)
	}
	name := r.Name
	if name == "" {
		name = fmt.Sprintf("ref%d%s", i+1, extByBytes(body))
	}
	p := filepath.Join(dir, fmt.Sprintf("%d-%s", time.Now().UnixNano(), filepath.Base(name)))
	if err := os.WriteFile(p, body, 0o600); err != nil {
		return "", errf("bad_params", "request", "写临时参考图失败: %v", err)
	}
	return p, nil
}

// decodeDataURI 解 data:image/png;base64,xxx。
func decodeDataURI(s string) ([]byte, error) {
	i := strings.Index(s, ",")
	if i < 0 {
		return nil, fmt.Errorf("缺少逗号分隔")
	}
	return base64.StdEncoding.DecodeString(s[i+1:])
}

// mimeByExt 由扩展名推 mime（只认常见图片类型）。
func mimeByExt(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".bmp":
		return "image/bmp"
	}
	return ""
}

// mimeByMagic 从字节魔数推 MIME（扩展名不可靠时的兵底）。
func mimeByMagic(b []byte) string {
	switch {
	case len(b) >= 8 && string(b[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF:
		return "image/jpeg"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp"
	case len(b) >= 6 && string(b[:6]) == "GIF87a" || len(b) >= 6 && string(b[:6]) == "GIF89a":
		return "image/gif"
	case len(b) >= 2 && b[0] == 'B' && b[1] == 'M':
		return "image/bmp"
	}
	return ""
}

// extByBytes 由魔数推扩展名。
func extByBytes(b []byte) string {
	if len(b) > 12 {
		switch {
		case b[0] == 0x89 && b[1] == 'P':
			return ".png"
		case b[0] == 0xFF && b[1] == 0xD8:
			return ".jpg"
		case string(b[0:3]) == "GIF":
			return ".gif"
		case string(b[0:4]) == "RIFF":
			return ".webp"
		}
	}
	return ".png"
}
