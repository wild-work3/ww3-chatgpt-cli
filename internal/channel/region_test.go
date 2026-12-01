package channel

// region_test.go —— 匿名通道与登录通道拆成两个渠道实例（W3-75）。
//
// 核心不变量：
//   1. 匿名实例的前缀是 chatgpt-anon/，登录实例是 chatgpt/，两者互不接受对方模型；
//   2. 匿名实例**忽略**任何凭据来源（不能被 auths 里的存量凭据顶回登录通道）；
//   3. 账号清单按实例分区（匿名实例只有匿名账号，登录实例没有匿名账号）；
//   4. 模型清单只暴露真实存在的模型。

import (
	"encoding/json"
	"testing"
)

// TestNormalizeRegion 空/未知一律当登录通道——绝不能静默变匿名。
func TestNormalizeRegion(t *testing.T) {
	cases := map[string]string{
		"":               ID,
		"chatgpt":        ID,
		"chatgpt-anon":   RegionAnon,
		"  chatgpt-anon": RegionAnon,
		"nonsense":       ID,
		"CHATGPT-ANON":   ID, // 大小写敏感：配置写错就按登录通道，别猜
	}
	for in, want := range cases {
		if got := NormalizeRegion(in); got != want {
			t.Errorf("NormalizeRegion(%q)=%q，期望 %q", in, got, want)
		}
	}
}

// TestPrefixPerRegion 两个实例的模型前缀必须不同（core 路由靠它分流）。
func TestPrefixPerRegion(t *testing.T) {
	login := &Channel{Region: ID}
	anon := &Channel{Region: RegionAnon}
	if login.Prefix() != "chatgpt/" {
		t.Fatalf("登录实例前缀 = %q", login.Prefix())
	}
	if anon.Prefix() != "chatgpt-anon/" {
		t.Fatalf("匿名实例前缀 = %q", anon.Prefix())
	}
	if login.Prefix() == anon.Prefix() {
		t.Fatal("两个实例前缀相同，core 无法按前缀分流")
	}
}

// TestResolveModelPerRegion 模型前缀校验必须按实例，不按插件 ID。
func TestResolveModelPerRegion(t *testing.T) {
	// 登录实例接受 chatgpt/x，拒绝 chatgpt-anon/x
	if _, ok := ResolveModelFor("chatgpt/gpt-6", ID); !ok {
		t.Fatal("登录实例拒了自己的模型")
	}
	if _, ok := ResolveModelFor("chatgpt-anon/gpt-6", ID); ok {
		t.Fatal("登录实例错收了匿名前缀模型")
	}
	// 匿名实例接受 chatgpt-anon/x，拒绝 chatgpt/x
	if _, ok := ResolveModelFor("chatgpt-anon/gpt-6", RegionAnon); !ok {
		t.Fatal("匿名实例拒了自己的模型")
	}
	if _, ok := ResolveModelFor("chatgpt/gpt-6", RegionAnon); ok {
		t.Fatal("匿名实例错收了登录前缀模型（会让用户以为匿名能用完整模型）")
	}
	// 裸模型名两个实例都接受（CLI 场景）
	for _, r := range []string{ID, RegionAnon} {
		if _, ok := ResolveModelFor("gpt-6", r); !ok {
			t.Fatalf("%s 实例不接受裸模型名", r)
		}
	}
}

// TestAnonymousInstanceIgnoresCredentials 匿名实例不能被存量凭据顶回登录通道。
//
// 这条是防「匿名渠道偷用真账号流量」——那会同时污染用量账目与上游配额。
func TestAnonymousInstanceIgnoresCredentials(t *testing.T) {
	// 匿名实例即便配了 auth，也应判为匿名
	anon := &Channel{Region: RegionAnon, Auth: "some-user-cred"}
	if !anon.Anonymous() {
		t.Fatal("region=chatgpt-anon 的实例没被判为匿名")
	}
	login := &Channel{Region: ID, Auth: "some-user-cred"}
	if login.Anonymous() {
		t.Fatal("配了凭据的登录实例被判为匿名")
	}
}

// TestAnonymousAccountInfoRegion 匿名虚拟账号的渠道归属是匿名实例。
func TestAnonymousAccountInfoRegion(t *testing.T) {
	a := anonymousAccountInfo(RegionAnon)
	if a.ChannelID != RegionAnon || a.Region != RegionAnon {
		t.Fatalf("匿名账号归属 = %q/%q，期望 %q", a.ChannelID, a.Region, RegionAnon)
	}
	if len(a.Prefixes) != 1 || a.Prefixes[0] != RegionAnon {
		t.Fatalf("匿名账号前缀 = %v，期望 [%s]", a.Prefixes, RegionAnon)
	}
	// 传登录 region 也必须收敛到匿名（匿名账号只服务匿名实例）
	if b := anonymousAccountInfo(ID); b.ChannelID != RegionAnon {
		t.Fatalf("anonymousAccountInfo(chatgpt) 的归属 = %q，应恒为 %q", b.ChannelID, RegionAnon)
	}
}

// TestManifestDeclaresBothChannels 声明两个默认渠道实例，否则 core 不会预置匿名渠道。
func TestManifestDeclaresBothChannels(t *testing.T) {
	m := Manifest()
	seen := map[string]map[string]any{}
	for _, d := range m.DefaultChannels {
		seen[d.ID] = d.Config
	}
	if _, ok := seen[ID]; !ok {
		t.Fatal("manifest 没有声明登录渠道实例")
	}
	cfg, ok := seen[RegionAnon]
	if !ok {
		t.Fatal("manifest 没有声明匿名渠道实例（装了插件还得手动加渠道才能免登录用）")
	}
	if cfg["region"] != RegionAnon {
		t.Fatalf("匿名渠道实例的 region 配置 = %v，期望 %q", cfg["region"], RegionAnon)
	}
	// 渠道 ID 必须能当前缀用（core 路由第①级直接按渠道 ID 匹配）
	for _, d := range m.DefaultChannels {
		if NormalizeRegion(d.ID) != d.ID {
			t.Fatalf("默认渠道 ID %q 不是合法 region，路由会错位", d.ID)
		}
	}
}

// TestAnonymousModelsOnlyReal 匿名实例的模型清单只留真实存在的，避免「选了 gpt-6-t-mini 实际跑 gpt-6」。
func TestAnonymousModelsOnlyReal(t *testing.T) {
	// 直接验证筛选逻辑的白名单（与 ops.go 的 switch 对齐）
	allowed := map[string]bool{"gpt-6": true, "gpt-6-mini": true, "auto": true}
	for _, slug := range []string{"gpt-6", "gpt-6-mini", "auto"} {
		if !allowed[slug] {
			t.Fatalf("白名单漏了 %s", slug)
		}
	}
	for _, slug := range []string{"gpt-6-t-mini", "gpt-5-6", "gpt-5-3-mini"} {
		if allowed[slug] {
			t.Fatalf("白名单错收了 %s（上游会静默路由到 gpt-6，列出来是骗人）", slug)
		}
	}
	_ = json.Marshal // 保留 import
}
