package cgpt

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestConvListPagePaginates 锁定 W3-84：面板只取一页，翻页元数据由插件算好。
//
// 旧实现走 ConvListAll：串行翻到最后一页才返回，会话多的账号首屏要等十几秒。
// 这里用一个假上游精确断言「只打了一次请求、参数是 offset/limit」。
func TestConvListPagePaginates(t *testing.T) {
	var hits int
	var gotQ string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, PathConversations) {
			w.WriteHeader(404)
			return
		}
		hits++
		gotQ = r.URL.RawQuery
		// offset=20 时返回 5 条、total=25 → has_prev=true, has_next=false
		offset := r.URL.Query().Get("offset")
		if offset == "20" {
			_, _ = w.Write([]byte(`{"items":[{"id":"c21"},{"id":"c22"},{"id":"c23"},{"id":"c24"},{"id":"c25"}],"total":25}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"c1"},{"id":"c2"}],"total":25}`))
	}))
	defer srv.Close()

	tr, err := NewTransport(&Transport{Base: srv.URL})
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	defer tr.Close()

	// 第一页
	p, err := tr.ConvListPage(0, 20, "updated")
	if err != nil {
		t.Fatalf("首页失败: %v", err)
	}
	if hits != 1 {
		t.Fatalf("首页应只打一次上游请求，实际 %d 次（旧实现会翻到底）", hits)
	}
	if len(p.Items) != 2 || p.Total != 25 {
		t.Fatalf("首页数据错: %+v", p)
	}
	if p.HasPrev {
		t.Fatal("首页不应有上一页")
	}
	if !p.HasNext {
		t.Fatal("还有剩余条目时应标记 has_next")
	}
	if !strings.Contains(gotQ, "limit=20") || !strings.Contains(gotQ, "offset=0") {
		t.Fatalf("翻页参数未下发: %s", gotQ)
	}

	// 最后一页
	p2, err := tr.ConvListPage(20, 20, "updated")
	if err != nil {
		t.Fatalf("第二页失败: %v", err)
	}
	if hits != 2 {
		t.Fatalf("翻页应再打一次请求，实际共 %d 次", hits)
	}
	if !p2.HasPrev || p2.HasNext {
		t.Fatalf("末页翻页标记错: prev=%v next=%v", p2.HasPrev, p2.HasNext)
	}
	if p2.Offset != 20 || p2.Limit != 20 {
		t.Fatalf("末页分页元数据错: %+v", p2)
	}
}

// TestConvListPageDefaults 缺省参数：limit 回 20、offset 负值归零（面板传错不该 500）。
func TestConvListPageDefaults(t *testing.T) {
	var gotQ string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQ = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"items":[],"total":0}`))
	}))
	defer srv.Close()
	tr, err := NewTransport(&Transport{Base: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	p, err := tr.ConvListPage(-5, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Offset != 0 || p.Limit != 20 {
		t.Fatalf("缺省值错: %+v", p)
	}
	if !strings.Contains(gotQ, "offset=0") || !strings.Contains(gotQ, "limit=20") {
		t.Fatalf("缺省参数未归一: %s", gotQ)
	}
	if p.HasPrev || p.HasNext {
		t.Fatalf("空列表不应有翻页: %+v", p)
	}
}
