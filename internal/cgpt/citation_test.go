package cgpt

import "testing"

// TestCitationFilter 覆盖三类：整段标记、被切碎的标记、形似但非标记的文本。
func TestCitationFilter(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want string
	}{
		{"无标记", []string{"hello ", "world"}, "hello world"},
		{"整段标记", []string{`abc<Cite refs={["turn1search0"]}/>def`}, "abcdef"},
		{"标记被切碎", []string{`abc<Cit`, `e refs={["tu`, `rn1search0"]}/`, `>def`}, "abcdef"},
		{"连续两个标记", []string{`a<Cite refs={["x"]}/><Cite refs={["y"]}/>b`}, "ab"},
		{"形似但不是标记", []string{`a<Cit`, `y> b`}, "a<City> b"},
		{"尾部半截前缀", []string{`abc<`, `Cite`, ` refs={["z"]}/>d`}, "abcd"},
		{"空输入", []string{""}, ""},
		{"标记后无内容", []string{`abc<Cite refs={["q"]}/>`}, "abc"},
	}
	for _, c := range cases {
		f := &CitationFilter{}
		var got string
		for _, d := range c.in {
			got += f.Write(d)
		}
		got += f.Flush()
		if got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

// TestCitationFilterLongUnclosed 未闭合且超长时必须放弃扣留（不能无限缓冲）。
func TestCitationFilterLongUnclosed(t *testing.T) {
	f := &CitationFilter{}
	var got string
	got += f.Write("<Cite refs=" + string(make([]byte, 0)))
	// 灌入超长内容（不含 "/>"）
	long := make([]rune, maxCiteLen+100)
	for i := range long {
		long[i] = 'a'
	}
	got += f.Write(string(long))
	got += f.Flush()
	if len(got) < maxCiteLen {
		t.Fatalf("超长未闭合标记应被放出，实际只得到 %d 字节", len(got))
	}
}
