package cgpt

// 图片上传：把本地文件变成上游可引用的 file_id。
//
// 上游有**两条路**，抓包（2026-10-26 SAZ）里两条都出现过：
//
//	路 A（三步）  POST /backend-api/files/upload_reservations   预占，拿 upload_url
//	              POST /backend-api/files                       登记元数据，拿 file_id + upload_url
//	              PUT  <azure blob upload_url>                  直传原始字节
//	              POST /backend-api/files/process_upload_stream  服务端处理（NDJSON 三帧）
//
//	路 B（两步）  POST /files/upload_reservations → PUT → POST /files/upload_reservations/<rid>/claim_and_finish
//	              省掉 POST /files：reservation_id 本身就是 file_id。
//
// 本项目用**路 A**（chatgpt2api 也是这条，只是它的 finish 端点已过时）：
// 路 B 依赖 reservation 的 15 分钟窗口，中间失败就没法重试。
//
// 关键约束（照抄就会踩）：
//   - PUT 到 Azure Blob 时**不能带 Authorization**（SAS 在 URL query 里），
//     但必须带 x-ms-blob-type / x-ms-version / x-ms-blob-content-type；
//   - 上传完成后必须调 process_upload_stream，否则 file_id 不可用于对话；
//   - 该端点返回的 `Content-Type: text/event-stream` 但 body 是**每行裸 JSON**（无 data: 前缀）；
//   - 图片在消息体里用 `sediment://<file_id>`，不是 `file-service://`。

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

// 上传端点。
const (
	PathUploadReservations = "/backend-api/files/upload_reservations"
	PathFiles              = "/backend-api/files"
	PathProcessUpload      = "/backend-api/files/process_upload_stream"
	PathClaimAndFinish     = "/backend-api/files/upload_reservations/%s/claim_and_finish"
)

// 上传相关常量（抓包实测值）。
const (
	UploadEntrySurface  = "chat_composer"
	UploadUseCaseImage  = "multimodal"
	UploadUseCaseAPK    = "ace_upload"
	UploadLibMode       = "opportunistic"
	UploadMaxSizeMB     = 512 // 上游 file_attachment_limits.max_size_mb
	UploadReserveTTLSec = 15 * 60
	UploadURLTTLSec     = 5 * 60
)

// Uploaded 是上传成功的结果。
type Uploaded struct {
	FileID    string `json:"file_id"`
	Name      string `json:"name"`
	MimeType  string `json:"mime_type"`
	SizeBytes int64  `json:"size_bytes"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	// LibraryFileID 是库文件 ID（可选，只用于展示）
	LibraryFileID string `json:"library_file_id,omitempty"`
}

// reservation 是 upload_reservations 的响应。
type reservation struct {
	Eligible          bool   `json:"eligible"`
	ReservationID     string `json:"reservation_id"`
	UploadURL         string `json:"upload_url"`
	UploadURLExpires  string `json:"upload_url_expires_at"`
	ReservationExpire string `json:"reservation_expires_at"`
}

// UploadImage 上传一张图，返回可放进对话的 Attachment。
//
// 分四步：预占 → 登记 → 直传 Azure → 服务端处理。
func (t *Transport) UploadImage(path string) (*Attachment, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, NewErr(CUsage, "读图片 %q 失败: %v", path, err)
	}
	mime, err := mimeOfFile(path, b)
	if err != nil {
		return nil, err
	}
	if sz := int64(len(b)); sz > int64(UploadMaxSizeMB)<<20 {
		return nil, NewErr(CUsage, "图片 %q 有 %d 字节，超过上游上限 %d MB", filepath.Base(path), sz, UploadMaxSizeMB)
	}
	w, h := ImageSize(b)
	name := filepath.Base(path)
	up, err := t.upload(b, name, mime, w, h)
	if err != nil {
		return nil, err
	}
	return &Attachment{
		FileID: up.FileID, Width: w, Height: h,
		SizeBytes: int64(len(b)), MimeType: mime, Name: name,
	}, nil
}

// upload 走完整四步。
func (t *Transport) upload(b []byte, name, mime string, w, h int) (*Uploaded, error) {
	// ① 预占（可失败但非致命：老账号可能没有 reservation 资格）
	res, _ := t.reserve()

	// ② 登记元数据，拿 file_id 与 upload_url
	regBody := map[string]any{
		"entry_surface":                   UploadEntrySurface,
		"file_name":                       name,
		"file_size":                       len(b),
		"client_resolved_mime_type":       mime,
		"mime_resolution_source":          "filename_extension",
		"mime_type":                       mime,
		"reset_rate_limits":               false,
		"supports_direct_azure_multipart": true,
		"timezone_offset_min":             -480,
		"use_case":                        UploadUseCaseImage,
		"store_in_library":                true,
		"library_persistence_mode":        UploadLibMode,
	}
	st, m, raw, err := t.DoJSON("POST", PathFiles, regBody, map[string]string{"content-type": "application/json"})
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, StatusError("POST", PathFiles, st, raw)
	}
	fileID, _ := m["file_id"].(string)
	uploadURL, _ := m["upload_url"].(string)
	if fileID == "" {
		return nil, NewErr(CUpstream, "POST /files 未返回 file_id: %s", Trunc(string(raw), 400))
	}
	if uploadURL == "" && res != nil {
		uploadURL = res.UploadURL
	}
	if uploadURL == "" {
		return nil, NewErr(CUpstream, "POST /files 未返回 upload_url（且预占也没拿到）")
	}

	// ③ 直传 Azure Blob（SAS 在 URL 里，不能带 Authorization）
	if err := t.putBlob(uploadURL, b, mime); err != nil {
		return nil, err
	}

	// ④ 服务端处理（NDJSON 三帧）
	libID, err := t.processUpload(fileID, name, mime)
	if err != nil {
		return nil, err
	}
	return &Uploaded{
		FileID: fileID, Name: name, MimeType: mime,
		SizeBytes: int64(len(b)), Width: w, Height: h, LibraryFileID: libID,
	}, nil
}

// reserve 预占一次上传槽（失败不影响主流程，返回 nil）。
func (t *Transport) reserve() (*reservation, error) {
	body := map[string]any{
		"intended_use_case":       "my_files",
		"entry_surface":           UploadEntrySurface,
		"requires_gizmo_id":       false,
		"store_in_library":        true,
		"library_persistence_mode": UploadLibMode,
	}
	st, m, raw, err := t.DoJSON("POST", PathUploadReservations, body, map[string]string{"content-type": "application/json"})
	if err != nil || st != 200 {
		_ = raw
		return nil, err
	}
	r := &reservation{}
	j, _ := json.Marshal(m)
	_ = json.Unmarshal(j, r)
	if r.UploadURL == "" {
		return nil, nil
	}
	return r, nil
}

// putBlob 直传 Azure Blob。
//
// 必须**自建请求**（不能用 t.newReq）：那个会带完整 chatgpt 头族 + Authorization，
// 而 Blob 侧只认 SAS query，多带 Authorization 会 403。
func (t *Transport) putBlob(uploadURL string, b []byte, mime string) error {
	req, err := fhttp.NewRequest("PUT", uploadURL, strings.NewReader(string(b)))
	if err != nil {
		return NewErr(CUsage, "构造 Blob 上传请求失败: %v", err)
	}
	req.Header = fhttp.Header{
		"content-type":            {mime},
		"x-ms-blob-type":          {"BlockBlob"},
		"x-ms-version":            {"2020-04-08"},
		"x-ms-blob-content-type":  {mime},
		"origin":                  {"https://chatgpt.com"},
		"referer":                 {"https://chatgpt.com/"},
		"sec-fetch-site":          {"cross-site"},
		"sec-fetch-mode":          {"cors"},
		"sec-fetch-dest":          {"empty"},
		"user-agent":              {t.UA},
		"accept":                  {"*/*"},
		"accept-language":         {"en,en-GB;q=0.9,en-US;q=0.8"},
	}
	req.Header[fhttp.HeaderOrderKey] = []string{"content-type", "x-ms-blob-type", "x-ms-version",
		"x-ms-blob-content-type", "origin", "referer", "sec-fetch-site", "sec-fetch-mode",
		"sec-fetch-dest", "user-agent", "accept", "accept-language"}
	req.Header[fhttp.PHeaderOrderKey] = []string{":method", ":authority", ":scheme", ":path"}

	resp, err := t.cli.Do(req)
	if err != nil {
		return NewErr(CUpstream, "上传到 Blob 失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 201 && resp.StatusCode != 200 {
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return NewErr(CUpstream, "Blob 上传返回 HTTP %d: %s", resp.StatusCode, Trunc(string(buf), 300))
	}
	return nil
}

// processUpload 让服务端处理文件，返回 library_file_id（可能为空）。
//
// 响应声明 `text/event-stream` 但 body 是每行裸 JSON（无 `data:` 前缀）：
//
//	{"event":"file.processing.started",...}
//	{"event":"file.processing.file_ready",...}
//	{"event":"file.processing.completed","extra":{"metadata_object_id":"libfile_…",…}}
func (t *Transport) processUpload(fileID, name, mime string) (string, error) {
	body := map[string]any{
		"entry_surface":             UploadEntrySurface,
		"file_id":                   fileID,
		"file_name":                 name,
		"index_for_retrieval":       false,
		"library_persistence_mode":  UploadLibMode,
		"metadata":                  map[string]any{"store_in_library": true, "is_project_thread": false},
		"mime_type":                 mime,
		"use_case":                  UploadUseCaseImage,
	}
	raw, _ := json.Marshal(body)
	st, b, err := t.Do("POST", PathProcessUpload, raw, map[string]string{"content-type": "application/json"})
	if err != nil {
		return "", err
	}
	if st != 200 {
		return "", StatusError("POST", PathProcessUpload, st, b)
	}
	var libID string
	done := false
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "data: ")
		if line == "" || line == "[DONE]" {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch str(ev["event"]) {
		case "file.processing.completed":
			done = true
			if ex, ok := ev["extra"].(map[string]any); ok {
				libID = str(ex["metadata_object_id"])
			}
		}
	}
	if !done {
		return "", NewErr(CUpstream, "文件处理未完成（未收到 file.processing.completed）: %s", Trunc(string(b), 400))
	}
	return libID, nil
}

// mimeOfFile 由扩展名推 mime（**推不出就报错，不猜**）。
func mimeOfFile(path string, b []byte) (string, error) {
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
	// 扩展名不可靠时看魔数（只认常见四种）
	if len(b) > 12 {
		switch {
		case b[0] == 0x89 && b[1] == 'P' && b[2] == 'N' && b[3] == 'G':
			return "image/png", nil
		case b[0] == 0xFF && b[1] == 0xD8:
			return "image/jpeg", nil
		case string(b[0:4]) == "GIF8":
			return "image/gif", nil
		case string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP":
			return "image/webp", nil
		}
	}
	return "", NewErr(CUsage, "无法判断 %q 的图片类型（扩展名与魔数都不认识；支持 png/jpg/webp/gif/bmp）", filepath.Base(path))
}

// ImageSize 从文件头读宽高（不解码整图，纯标准库）。
//
// 读不出返回 0,0——上游接受缺省尺寸，不臆造。
func ImageSize(b []byte) (w, h int) {
	if len(b) < 24 {
		return 0, 0
	}
	// PNG: IHDR 在 16..24
	if b[0] == 0x89 && b[1] == 'P' && b[2] == 'N' && b[3] == 'G' && len(b) >= 24 {
		return int(be32(b[16:20])), int(be32(b[20:24]))
	}
	// GIF: 6..10 little endian
	if string(b[0:3]) == "GIF" {
		return int(le16(b[6:8])), int(le16(b[8:10]))
	}
	// JPEG: 扫 SOFn 段
	if b[0] == 0xFF && b[1] == 0xD8 {
		for i := 2; i+9 < len(b); {
			if b[i] != 0xFF {
				i++
				continue
			}
			marker := b[i+1]
			if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
				i += 2
				continue
			}
			if i+4 > len(b) {
				break
			}
			segLen := int(be16(b[i+2 : i+4]))
			// SOF0..SOF15（排除 0xC4 DHT / 0xC8 JPG / 0xCC DAC）
			if marker >= 0xC0 && marker <= 0xCF && marker != 0xC4 && marker != 0xC8 && marker != 0xCC {
				if i+9 <= len(b) {
					h = int(be16(b[i+5 : i+7]))
					w = int(be16(b[i+7 : i+9]))
					return w, h
				}
			}
			i += 2 + segLen
		}
	}
	// WEBP: VP8X / VP8 / VP8L
	if len(b) > 30 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP" {
		switch string(b[12:16]) {
		case "VP8X":
			w = int(uint32(b[24])|uint32(b[25])<<8|uint32(b[26])<<16) + 1
			h = int(uint32(b[27])|uint32(b[28])<<8|uint32(b[29])<<16) + 1
			return w, h
		case "VP8 ":
			return int(le16(b[26:28]) & 0x3FFF), int(le16(b[28:30]) & 0x3FFF)
		case "VP8L":
			bits := uint32(b[21]) | uint32(b[22])<<8 | uint32(b[23])<<16 | uint32(b[24])<<24
			w = int(bits&0x3FFF) + 1
			h = int((bits>>14)&0x3FFF) + 1
			return w, h
		}
	}
	return 0, 0
}

func be16(b []byte) uint16 { return uint16(b[0])<<8 | uint16(b[1]) }
func be32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}
func le16(b []byte) uint16 { return uint16(b[1])<<8 | uint16(b[0]) }

// DownloadImage 把 sediment:// 指针换成真图片字节（两步）。
//
//	① GET /backend-api/files/download/<file_id>?conversation_id=…&download_intent=false&inline=true
//	   → {"status":"success","download_url":"https://chatgpt.com/backend-api/estuary/content?id=…&sig=…"}
//	② GET <download_url> → 图片字节
//
// 第三个返回值是第①步拿到的**签名直链**（`estuary/content?id=…&ts=…&sig=…`），
// 供 response_format=url 直接交给调用方；**sig 有有效期（约几分钟）**，不能缓存复用。
func (t *Transport) DownloadImage(fileID, convID string) ([]byte, string, string, error) {
	if fileID == "" {
		return nil, "", "", NewErr(CUsage, "DownloadImage 需要 file_id")
	}
	p := "/backend-api/files/download/" + fileID +
		"?conversation_id=" + convID + "&download_intent=false&inline=true&include_library_file_state=true"
	st, m, raw, err := t.DoJSON("GET", p, nil, nil)
	if err != nil {
		return nil, "", "", err
	}
	if st != 200 {
		return nil, "", "", StatusError("GET", p, st, raw)
	}
	dlURL := str(m["download_url"])
	if dlURL == "" {
		return nil, "", "", NewErr(CUpstream, "下载接口未返回 download_url: %s", Trunc(string(raw), 400))
	}
	name := str(m["file_name"])
	// 第二步：绝对 URL（estuary content，自带签名）
	if !strings.HasPrefix(dlURL, "http") {
		dlURL = t.Base + dlURL
	}
	st2, body, err := t.DoAbs("GET", dlURL, nil, nil)
	if err != nil {
		return nil, "", "", err
	}
	if st2 != 200 {
		return nil, "", "", StatusError("GET", dlURL, st2, body)
	}
	if name == "" {
		name = fileID
	}
	return body, name, dlURL, nil
}

// DoAbs 对绝对 URL 发请求（复用同一 cookie jar 与头族）。
func (t *Transport) DoAbs(method, absURL string, body []byte, extra map[string]string) (int, []byte, error) {
	req, err := fhttp.NewRequest(method, absURL, strings.NewReader(string(body)))
	if err != nil {
		return 0, nil, NewErr(CUsage, "构造请求失败: %v", err)
	}
	h := t.header(extra)
	// estuary 是 CDN 路径，sec-fetch-site 应为 same-origin，referer 保持首页
	req.Header = h
	resp, err := t.cli.Do(req)
	if err != nil {
		return 0, nil, NewErr(CUpstream, "%s %s 请求失败: %v", method, Trunc(absURL, 120), err)
	}
	defer resp.Body.Close()
	b, err := readAllMaybeGzip(resp)
	if err != nil {
		return resp.StatusCode, nil, NewErr(CUpstream, "读响应失败: %v", err)
	}
	return resp.StatusCode, b, nil
}

// SaveImage 把字节落盘到 dir，返回路径。
func SaveImage(dir, created string, i int, body []byte, name string) (string, error) {
	if dir == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", NewErr(CUsage, "创建输出目录失败: %v", err)
	}
	ext := filepath.Ext(name)
	if ext == "" {
		ext = extOfBytes(body)
	}
	fn := fmt.Sprintf("%s-%d%s", created, i, ext)
	p := filepath.Join(dir, fn)
	if err := os.WriteFile(p, body, 0o644); err != nil {
		return "", NewErr(CUsage, "写图片 %q 失败: %v", p, err)
	}
	return p, nil
}

// extOfBytes 由魔数推扩展名（下载回来的文件名可能没扩展名）。
func extOfBytes(b []byte) string {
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

// NowStamp 返回文件命名用的时间戳（YYYYMMDD-HHMMSS）。
func NowStamp() string { return time.Now().Format("20060102-150405") }
