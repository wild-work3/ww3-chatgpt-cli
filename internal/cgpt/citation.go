package cgpt

// 流式引用标记过滤。
//
// chatgpt 的搜索回答正文里会夹带上游内部标记 `<Cite refs={["turn422074search0"]}/>`。
// 它不是 OpenAI 兼容协议的任何字段，直接透传会污染下游（CLI 用户看到乱码，core 聚合正文里
// 也会留下它）。但**不能等整段收完再剥**——那是把流式退化成非流式。
//
// 做法：增量过滤。正常情况下直接透传；一旦遇到可能是 "<Cite refs=" 的前缀，就把尾巴扣住，
// 等后续 delta 拼上再判断：确认是引用标记就整段丢弃，确认不是就原样放出。
// 扣住的量有上限（len(marker)+maxCiteLen），不会无限堆积。

import "strings"

const citeMarker = "<Cite refs="

// maxCiteLen 是单个引用标记的长度上限（refs 里通常 1~8 个 id，实测 <120 字节）。
const maxCiteLen = 2048

// CitationFilter 增量剥离 <Cite refs={...}/> 标记。
//
// 用法：
//
//	f := &CitationFilter{}
//	out := f.Write(delta)   // 可安全为空串
//	...
//	tail := f.Flush()       // 流结束时把扣住的残余放出
type CitationFilter struct {
	pending string // 扣住的尾巴（可能是标记前缀，也可能不是）
}

// Write 送入一段增量，返回可以立即发下游的文本。
func (f *CitationFilter) Write(delta string) string {
	if delta == "" {
		return ""
	}
	s := f.pending + delta
	f.pending = ""
	for {
		i := strings.Index(s, citeMarker)
		if i < 0 {
			// 没有完整标记：检查尾部是否是标记的前缀（如 "<Cit"），是就扣住等下次
			hold := partialSuffix(s, citeMarker)
			f.pending = s[len(s)-hold:]
			return s[:len(s)-hold]
		}
		// 找到标记起始，找结束 "/>"
		j := strings.Index(s[i:], "/>")
		if j < 0 {
			// 标记还没收完：若已超长则认定不是标记（放出，避免无限扣留）
			if len(s)-i > maxCiteLen {
				hold := partialSuffix(s, citeMarker)
				f.pending = s[len(s)-hold:]
				return s[:len(s)-hold]
			}
			f.pending = s[i:]
			return s[:i]
		}
		s = s[:i] + s[i+j+2:]
	}
}

// Flush 放出残余（流正常结束时调用一次）。
func (f *CitationFilter) Flush() string {
	s := f.pending
	f.pending = ""
	return s
}

// partialSuffix 返回 s 末尾与 marker 前缀匹配的最大长度。
func partialSuffix(s, marker string) int {
	max := len(marker) - 1
	if len(s) < max {
		max = len(s)
	}
	for n := max; n > 0; n-- {
		if strings.HasSuffix(s, marker[:n]) {
			return n
		}
	}
	return 0
}
