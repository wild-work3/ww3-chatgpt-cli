package cgpt

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

// TestUserInfoLoggedIn 覆盖 W3-73 的判据：`/backend-api/me` 对无效凭据也回 200，
// 内容是匿名会话（id 前缀 `ua-`、email 空），所以「200 即登录成功」是错的。
//
// 这是「登录向导报 success、凭据却完全没用」的直接原因：假 cookie 也能过验活，
// 于是无效凭据被写进 auths，用户看到登录成功但对话 401。
func TestUserInfoLoggedIn(t *testing.T) {
	cases := []struct {
		name string
		ui   *UserInfo
		want bool
	}{
		{"匿名会话（实测形态）", &UserInfo{ID: "ua-aa0fdf78-e39a-4f36-95c9-e13474ecba26"}, false},
		{"有 email 即已登录", &UserInfo{ID: "u-1", Email: "a@b.com"}, true},
		{"真实账号 id（非 ua- 前缀）", &UserInfo{ID: "user-abc123"}, true},
		{"空对象", &UserInfo{}, false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := c.ui.LoggedIn(); got != c.want {
			t.Errorf("%s: LoggedIn() = %v，期望 %v（id=%q email=%q）", c.name, got, c.want, c.ui.GetID(), c.ui.GetEmail())
		}
	}
}

// TestImportWebDoesNotSave 锁定「先验活后落盘」这条门：
// 构造凭据不得产生任何磁盘副作用，否则校验失败的无效凭据会留在 auths 里。
func TestImportWebDoesNotSave(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(Config{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cred, err := c.ImportWeb("fake=1", "x.y.z", "")
	if err != nil {
		t.Fatalf("ImportWeb: %v", err)
	}
	if cred.Name == "" {
		t.Fatal("ImportWeb 应推出凭据文件名（存进 cred.Name）")
	}
	// 未显式 SaveCred 前，auths 目录里不应有任何 .json
	des, err := readDirNames(dir + "/auths")
	if err != nil {
		return // 目录都没建 = 更没落盘
	}
	for _, n := range des {
		if len(n) > 5 && n[len(n)-5:] == ".json" {
			t.Fatalf("ImportWeb 产生了磁盘副作用：auths/%s", n)
		}
	}
}

// GetID / GetEmail 只是测试里的 nil 安全访问器（避免每处判空）。
func (u *UserInfo) GetID() string {
	if u == nil {
		return ""
	}
	return u.ID
}

func (u *UserInfo) GetEmail() string {
	if u == nil {
		return ""
	}
	return u.Email
}

// readDirNames 读目录内文件名（目录不存在返回 err，调用方按需忽略）。
func readDirNames(dir string) ([]string, error) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(des))
	for _, d := range des {
		out = append(out, d.Name())
	}
	return out, nil
}

// TestApplyCredSendsBearer 是本轮（W3-75）踩到的真 bug 的回归：
//
// `ImportWeb` 只返回 Credential，若调用方忘了 ApplyCred，紧接着的 Me()
// 就是一个**不带 Authorization 的匿名请求** —— 上游同样回 200（`ua-...` 匿名会话），
// 于是正确凭据被判成「无效」。这个 bug 靠 mock client 测不出来，必须看真实出站请求头。
func TestApplyCredSendsBearer(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("authorization")
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"id":"user-abc123","email":"a@b.com","name":"T"}`)
	}))
	defer srv.Close()

	// 构造一个指向本地假上游的匿名 client（无凭据）
	c, err := Open(Config{BaseURL: srv.URL, DataDir: t.TempDir(), Anon: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	tok := "eyJhbGciOiJub25lIn0.eyJzdWIiOiJ1c2VyLWFiYzEyMyIsImVtYWlsIjoiYUBiLmNvbSJ9."
	cr, err := c.ImportWeb("oai-did=dev-1; oai-gn=tester", tok, "")
	if err != nil {
		t.Fatalf("ImportWeb: %v", err)
	}

	// 挂载前：Me() 不带 Bearer（这就是 bug 的现场）
	gotAuth = ""
	if _, err := c.T.Me(); err != nil {
		t.Logf("挂载前 Me 失败（预期，因为本地假上游不验）: %v", err)
	}
	if gotAuth != "" {
		t.Fatalf("挂载前居然带了 Authorization=%q（测试前提不成立）", gotAuth)
	}

	// 挂载后：必须带 Bearer
	c.ApplyCred(cr)
	gotAuth = ""
	if _, err := c.T.Me(); err != nil {
		t.Fatalf("挂载后 Me 失败: %v", err)
	}
	want := "Bearer " + tok
	if gotAuth != want {
		t.Fatalf("ApplyCred 之后出站请求没带正确 Bearer\ngot  = %q\nwant = %q\n"+
			"（这正是「粘贴正确凭据却报无效」的根因：验活请求是匿名的）", gotAuth, want)
	}
}
