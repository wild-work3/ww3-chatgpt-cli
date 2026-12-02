# chatgpt-cli

**ChatGPT（chatgpt.com）逆向通道 CLI / ww3 渠道插件。**

本仓可独立克隆、构建、运行：协议依赖是 `require github.com/wild-work3/ww3-protocol v1.2.0` + 提交的 `vendor/`（克隆即可离线构建），不依赖其他插件或 ww3 工作区。
命令外壳与 [ww3 协议契约](https://github.com/wild-work3/ww3-protocol) 对齐；
与独立插件 [`ww3-chatglm-cli`](https://github.com/wild-work3/ww3-chatglm-cli) 的功能差异见
[`docs/对齐评估.md`](docs/对齐评估.md)，**两插件互不依赖**。

---

## 1. 它是什么 / 不是什么

| 是 | 不是 |
|---|---|
| 一个可独立运行的 CLI（`chat`/`images`/`conv-*` 直接给人用） | 不是 HTTP 服务（不监听端口） |
| 一个 ww3 渠道插件（`call` 走 IPC 契约，core 可直接拉起） | 不实现三套下游协议（Chat/Responses/Anthropic 归 gateway） |
| 两条链路：**匿名**（无需账号）与 **网页会话**（导入浏览器凭据） | 不是官方 API 客户端（不用 `api.openai.com`，不用 `sk-` key） |
| 纯 Go（无 CGO、无浏览器、无 node） | 不内嵌 JS 引擎跑对抗算法（VM 已用 Go 重写，2.4ms） |

---

## 2. 快速开始

```bash
# 在本仓根目录构建本机平台（无需克隆主程序、契约仓或其他渠道插件）
bash build.sh  # Windows → dist/chatgpt-cli.exe
# 也可以仅使用 Go 直接构建：go build -o chatgpt-cli.exe ./cmd/chatgpt

# 匿名通道：零配置，只需一个出网代理（chatgpt.com 在境内需代理）
# **不给 --auth 就是匿名**（不再有 --anon 开关）
./chatgpt-cli.exe chat --proxy socks5h://127.0.0.1:1080 --prompt "用一句话介绍你自己"

# 联网搜索（匿名也支持）
./chatgpt-cli.exe chat --proxy socks5h://127.0.0.1:1080 --search --prompt "最新的 Go 版本是多少"

# 思考档位（--effort on 路由到 gpt-6-t-mini，上下文 34834 → 262144；首字 8~22 秒，耗 reason 额度）
./chatgpt-cli.exe chat --proxy socks5h://127.0.0.1:1080 --effort on --prompt "设计一个…小说大纲"

# 判断上游对抗算法是否升级（零配额，不发对话）
./chatgpt-cli.exe verify --proxy socks5h://127.0.0.1:1080
# 或只跑 sentinel 看详细指纹
./chatgpt-cli.exe chat --proxy socks5h://127.0.0.1:1080 --dry-run
```

### 2.1 导入网页凭据（解锁生图 / 会话管理 / 多轮）

1. 浏览器登录 <https://chatgpt.com>，F12 → Network，随便发一条消息；
2. 找 `POST /backend-api/f/conversation` 请求，复制两样：
   - **Request Headers → `authorization`**：`Bearer eyJhbGci…` 后面那段 JWT
   - **Request Headers → `cookie`**：整行（很长，含 `__Secure-next-auth.session-token.0/.1`）
3. 落盘：

```bash
./chatgpt-cli.exe login --data ./data \
  --cookie @cookie.txt \
  --access-token "$(cat token.txt)"
# → {"ok":true,"auth_file":"chatgpt-e688e82e135f","account_id":"456cae77-…","nickname":"Chong KS"}
```

之后给 `--auth` 即走网页链路：

```bash
./chatgpt-cli.exe chat --data ./data --auth chatgpt-e688e82e135f --prompt "你好"
./chatgpt-cli.exe chat --data ./data --auth auto --prompt "你好"   # 自动挑第一条未过期
```

规则很简单：**`--auth` 留空（或不传）= 匿名；传了就按名字加载凭据**。
`--auth auto` 是唯一例外（按目录顺序自动选）。

### 2.2 生图（0~N 张参考图）

```bash
# 文生图
./chatgpt-cli.exe images --data ./data --prompt "一只戴帽子的柴犬" --out-dir ./out

# 参考图改色（1 张）
./chatgpt-cli.exe images --data ./data --prompt "改成蓝色系，保持构图" --ref ./a.png --out-dir ./out

# 两张参考图合成（--ref 一个开关一张图，按给出顺序编号 1..N）
./chatgpt-cli.exe images --data ./data --prompt "把图 1 的图形放到图 2 的蓝底上" \
  --ref ./a.png --ref ./b.png --out-dir ./out
```

**不需要拼版、不需要第三方图床**——上游原生支持多图输入（消息体里 N 个
`image_asset_pointer`），这点比 glm 简单（glm 因 `chat_upload` 被 WAF 拦，只能拼版 + 图床）。

#### `--format` 到底管什么（很容易误解）

`--format` 只管 **IPC 载荷形态**（`b64_json` | `url`），**不影响落盘**。
默认行为就是**直接把真图片写磁盘**：

```bash
./chatgpt-cli.exe images --data ./data --prompt "画个绿方块"
# stdout: /data/images/1793030685-0.png      ← 真 PNG（89 50 4e 47 魔数）
```

三种常见用法：

| 想干什么 | 怎么写 |
|---|---|
| 要图片文件（最常用） | 默认就是（`--out-dir` 改目录，`--no-save` 关掉） |
| 要脚本里拿 JSON（带 b64） | `--raw`（或 `--no-save`） |
| 要给别的服务一个可 GET 的 URL | `--format url --raw` → `data[].url` 是**签名直链** `…/estuary/content?id=…&ts=…&sig=…` |

**为什么 IPC 缺省是 `b64_json`**（不是单纯为了对齐 glm2cli）：

1. [插件协议 §5.8.2](https://github.com/wild-work3/ww3-protocol/blob/main/docs/PLUGIN_PROTOCOL.md) 规定 `response_format` 缺省 `b64_json`，
   理由是“直链会过期”，b64 是**自包含**的，不依赖下游在有效期内取用；
2. chatgpt 的产物原本是 `sediment://file_…` 指针（不是 URL），**无论如何都要多一步下载**
   才能拿到字节；既然已经拿到了，b64 只是多一次 4/3 膨胀；
3. core/gateway 不碰二进制（W3-09）：插件回 b64，上层无需知道上游是 sediment / estuary 还是 CDN。

代价是 IPC 帧变大（1MB 图 → ~1.33MB JSONL）。所以 `--format url` 也保留：
此时插件给**签名直链**（有效期几分钟），适合“我只想转发 URL 给别的服务”。

> 早期实现里 `--format url` 错给了 `sediment://file_…` 指针（那不是 URL，调用方无法直接 GET），
> 已修为返回第①步拿到的 `estuary/content?id=…&sig=…` 签名直链。

---

## 3. 命令表

| 命令 | 说明 | 需要凭据 |
|---|---|---|
| `chat` | 流式对话（`--prompt/--cid/--parent/--model/--search/--effort/--title/--dry-run`；`--parent` 可省） | 可选 |
| `images` | 生图（`--prompt/--n/--size/--ratio/--ref*/--format/--out-dir/--no-save/--raw`） | ✅ |
| `conv-list` | 会话列表（`--limit/--offset/--grep`，内部翻页取全量） | ✅ |
| `conv-show` | 会话详情（标题 / 消息数 / page_info） | ✅ |
| `conv-history` | 单会话历史（按轮归并，剥引用标记） | ✅ |
| `conv-rename` | 改标题 | ✅ |
| `conv-delete` | 删会话（`--cid` 可重复，**硬删除不可恢复**，需 `--yes`） | ✅ |
| `conv-stop` | 中止正在生成的回答（**按 conversation_id**，内部自动取 conduit） | ✅ |
| `models` | 模型清单（`--list` 只打 slug） | 可选 |
| `user` | 账号信息（`GET /backend-api/me`，零配额） | ✅ |
| `quota` | 额度与限流（`wham/usage` + `limits_progress`，**零配额**） | ✅ |
| `accounts` | 本地凭据列表（离线）/ `--remove` 删除 | — |
| `auth` | 凭据状态 / `--refresh` 强制续期并落盘 | ✅ |
| `login` | 导入浏览器凭据（`--cookie`/`--access-token`/`--name`） | — |
| `stats` | 本地统计流水汇总（`<data>/stats/plugin@chatgpt@<YYYYMMDD>.jsonl`，W3-58 起平铺、目录名 stats） | — |
| `raw` | 直调上游接口（逃生门，`--method/--path/--body/--param`） | 可选 |
| `verify` | **升级预警门禁**（`--offline` 只读快照；漂移退码 7） | 可选 |
| `schema` | 机器可读契约（命令/事件/退出码/能力边界/gaps） | — |
| `version` | 版本 | — |
| `call` | **协议本体**（ww3 core 的唯一调用方式） | — |
| `manifest` / `ping` | 插件元数据 / 方法自检 | — |
| `systemone` | 契约要求存在；本渠道恒回 `not_supported` | — |

`--ref` 是**可重复开关**：`--ref a.png --ref b.jpg`，一个开关一张图，**不按逗号切分**
（data URI 本身合法含逗号）。

---

## 4. 匿名 vs 网页链路

两条链路**算法层完全同构**（同一套 sentinel 五步），只差四处：

| | 匿名 | 网页 |
|---|---|---|
| sentinel base path | `/backend-anon/` | `/backend-api/` |
| 对话端点 | `/backend-anon/conversation`（一步） | `/backend-api/f/conversation`（需 conduit 两段式） |
| 认证头 | 无 | `Authorization` + `chatgpt-account-id` + `oai-did` |
| SSE 帧形状 | 每帧完整 message | 首帧完整 + 后续 JSON Patch 增量 |

能力边界（`./chatgpt-cli.exe schema` 的 `abilities` 字段）：

| 能力 | 匿名 | 网页（free） |
|---|---|---|
| 对话 | ✅ | ✅ |
| 联网搜索 | ✅ | ✅ |
| 生图 | ❌（上游要求先登录） | ✅ |
| 参考图生图 | ❌ | ✅ |
| 会话管理 | ❌ | ✅ |
| 多轮续聊 | ❌（无 `conversation_id`） | ✅（`--cid` 即可，`--parent` 可省） |
| 输入上限 | ~24K token 或 ~122.9K 字符 | 同 |
| 额度 | 无 `limits_progress` | `reason`/`image_gen`/`file_upload` 等计数 |

---

## 5. 每轮对话的 5 步（以及怎么把首字延迟压到接近 0）

```
1. GET  /                                    拿 data-build（PoW 参数之一）
2. POST /backend-api/sentinel/chat-requirements/prepare   拿 prepare_token + PoW + dx 程序
3. POST …/finalize                           交 PoW + Turnstile，换**一次性** token
4. POST /backend-api/f/conversation/prepare  拿 conduit（60 秒 TTL）
5. POST /backend-api/f/conversation          唯一消耗配额的一步
```

**为什么每轮都重走**：sentinel token **一次性**，复用直接 403
`{"detail":"Unusual activity has been detected from your device. Try again later."}`。
conduit 更短命（60 秒）。

### 5.1 两层磁盘缓存（`<data>/cache/`）

| 文件 | 内容 | 失效条件 |
|---|---|---|
| `home.json` | 首页 `data-build` + script src | 30 分钟 / Base 或 UA 变了 |
| `sentinel-<账号\|anon>.json` | 预取的 sentinel token（一次性） | **读到即删**；最大 120 秒 |
| `fingerprint-<账号\|anon>.json` | 升级预警基线 | 2×120 秒（超龄不用于放行缓存 token） |

**token 预取**不是发明，是复刻真实网页：抓包显示浏览器在对话请求发出**后 1 秒**
（流还没结束）就跑完下一轮 finalize（`0248` 14:05:10 发 → `0257` 14:05:11 finalize →
`0286` 14:07:05 用它）。所以本 CLI 在流式进行中并行预取，下次调用直接消费。

实测（free 号，代理 `socks5h://…`）：

| 场景 | `sentinel_ms` | `home_ms` | `first_byte_ms` |
|---|---|---|---|
| 冷启动（无缓存） | 2135~2514 | 5887 | 123~391 |
| 热启动（命中预取） | **0** | **0~1** | 199~398 |

关闭方式：`--no-cache`（全部关）或 `--prefetch=false`（只关预取）。

### 5.2 升级预警门禁

`chat --dry-run` 只跑第 1~3 步（零配额、不发对话），用来**判断上游对抗算法是否升级**：

```bash
./chatgpt-cli.exe chat --dry-run
# {"data_build":"5d565800…","dx_ops":89,"dx_unknown":null,"pow_ms":0,"vm_ms":1,"vm_steps":630}
```

但更好的入口是 `verify`（专门给 cron/监控用，漂移时退出码 7）：

```bash
./chatgpt-cli.exe verify              # 真跑一遍 sentinel（零配额），与上次基线对比
./chatgpt-cli.exe verify --offline    # 不发任何请求，只判快照新鲜度
```

观测点与三档处置：

| 观测点 | 含义 | 档位 |
|---|---|---|
| `dx_unknown` 非空 | Go VM 不认识的新 opcode（一定算错 token） | **fatal** |
| `prepare_keys` / `finalize_keys` 变 | 上游响应契约变更 | **block** |
| `so_present` 变 | 可能换了算法 | **block** |
| `difficulty` 位宽变 | PoW 成本突变（6→7 位 = 16 倍） | **block** |
| 仅 `data_build` 变 | 前端发版，通常无害 | warn |

**fail-closed 的两层含义**：

1. 命中 `block`/`fatal` 时**不发业务请求**（否则拿到的可能是封号而不是报错）；
2. 命中时**不落盘新基线**——否则第二次运行就「看不到漂移」了，门禁只生效一次，
   这正是「升级不自知」的最坏形态。

确认要继续（比如已知上游只是加了个无害字段）加 `--allow-drift`。
`images` 在**上传参考图之前**会先跑一次 `EnsureFresh`（上传会消耗 `file_upload` 配额且带设备指纹，
若此时上游已升级，upload 本身就是一次可疑请求）。

---

## 6. 与 glm2cli 的差异（都是上游语义决定，不是偷懒）

| 项 | glm2cli | chatgpt-cli | 原因 |
|---|---|---|---|
| `conv-stop` | `--message-id` | `--cid` | 上游 `stop_conversation` 用 `conversation_id`，且需当轮 conduit |
| `conv-read` | 有（标记已读） | **无** | chatgpt 无未读计数（47 端点扫 `read\|unread` 零命中） |
| `agents` | 有 | **无** | chatgpt 无智能体 |
| 图片产物 | URL | `sediment://file_…` 指针 | 要两步换真 URL，且签名会过期 |
| 用量 | 有 token 计数 | **无**，只有 `limits_progress` | 上游不给 token 用量 |
| 参考图 | 拼版 + 图床 | 原生多图 | 上游直接收 N 个 `image_asset_pointer` |
| 首字延迟 | ~1 秒 | 冷启动 2~6 秒 / **热启动接近 0** | sentinel 一次性 token，靠预取缓存抵消 |
| 升级预警 | 无 | `verify` 命令 + 每轮指纹对比 | 上游风控升级时先报错而不是封号 |
| 思考档位 | 无（glm 是 `--effort thinking/deep_thinking`） | `--effort off\|auto\|on` | 枚举由渠道自定，`off` 是跨渠道通用值 |

---

## 6.1 思考档位（`--effort off|auto|on`）

### 契约位置（W3-32）

ww3 的统一契约是 **`--effort <档位>`**（IPC 字段 `reasoning_effort`）：

| 值 | 含义 | 谁定 |
|---|---|---|
| `off` | 不要求思考 | **所有渠道必须支持**（通用值） |
| `auto` | 交给上游自决（本渠道缺省） | 本渠道特定 |
| `on` | 显式要求思考 | 本渠道特定 |

**语义是 hint 级**，不是开关：`off` 不保证上游不思考，`on` 不保证上游一定返回 CoT。
以 `result.thought` 与 `turn_use_case` 为准（见下）。

**没有 low/medium/high**：free 号 11 个模型的 `thinking_efforts` 全是 `[]`、
`configurable_thinking_effort` 全是 `false`，`settings/user` 的
`available_options.backend_reasoning_effort` 只有 `["instant"]` 一档（付费号才有三档）。
所以本渠道只声明 `off|auto|on` 三档，`models.list` 的 `efforts` 字段同步。

### 它到底做了什么

**只有 `on` 才发 `system_hints: ["reason"]`**（顶层与 `messages[0].metadata` **两处双写**）。
`model` 字段**始终是 `auto`**，没改。上游收到后自己把 auto 路由到 `gpt-6-t-mini`。

```bash
# 显式要求思考（思考正文会自动作为 reasoning 事件输出，无需额外开关）
./chatgpt-cli.exe chat --data ./data --auth chatgpt-e688e82e135f \
  --effort on --prompt "设计一个程序员穿越异世界的小说大纲"
```

### 怎么确认真的走了思考

看 `result` 里的 `turn_use_case` —— 它是**上游**给的，不是客户端自己说的：

| 字段 | 非思考 | 思考 |
|---|---|---|
| `effort` | 请求档位回显（`auto`/`off`/`on`） | 同左 |
| `thought` | `false` | **`true`**（= 实际收到了 CoT 正文） |
| `turn_use_case` | `text` / `instant search` | **`thinking`** |
| `model` | `gpt-6` | **`gpt-6-t-mini`** |
| `reasoning_chars` | `0` | `65`（实测） |
| `reasoning_titles` | `null` | `["构思异界系统","构思了异界系统"]` |
| `reasoning_recap` | `"Worked for a second"` | `"Worked for 13s"` |

**注意 `effort` 与 `thought` 可以不一致**：实测 `--effort on` 的 4 次里有 2 次
`turn_use_case` 是 `text`（上游自决不思考），此时 `thought` 为 `false`。

实测输出（真实上游，2026-10-27）：

```json
{"type":"reasoning","delta":"我正在设计一套“法则可编译、AI会成长、推理有代价”的玄幻体系：主角林砚携带深算核，从解析术式起步，逐步改写宗门、战争与天道协议。"}
```

```json
{"effort":"on","thought":true,"turn_use_case":"thinking","model":"gpt-6-t-mini",
 "reasoning_chars":65,"reasoning_titles":["构思异界系统","构思了异界系统"],
 "reasoning_recap":"Worked for 13s"}
```

### 三个必知事实

1. **`--effort on` 只负责路由，不保证真思考**。上游按题目难度自己决定：问「3的5次方」虽然也路由到了
   `gpt-6-t-mini`，但 `turn_use_case` 是 `text`、`reasoning_chars` 是 0、`reasoning_recap` 是
   `"Worked for a second"`。要看到思考正文就得给需要推理的题目。
2. **上下文变大是白送的**：`gpt-6` 是 `34834`，`gpt-6-t-mini` 是 **`262144`**（7.5 倍）。
3. **思考正文无条件输出**：有就发 `reasoning` 事件，没有就不发。不做渠道级开关
   （`result.reasoning_chars` 已足够脚本判断）。

### 代价

| 项 | 实测 |
|---|---|
| 首字延迟 | 思考轮 `3005ms`（对比非思考 `738ms`），上游 `server_ttfvt_ms` 4919 vs 3607 |
| 总耗时 | 30K 字大纲用了 52.9 秒，思考 `Worked for 13s` |
| 额度 | 消耗 `reason`（free 号 15~16 次/窗口），result 的 `limits` 会回传剩余 |

### 与其他开关的组合

- `--search --effort on` 会发 `system_hints: ["search","reason"]`。**这个组合值未经抓包验证**
  （两者各自单独验证过），若上游不认会在错误里回显，不会静默错路由。
- IPC 侧同样支持：`chat.generate` 的 `reasoning_effort`（主流口径），
  `thinking: true` 等同 `on`；或模型名写 `chatgpt/gpt-6:think`（后缀触发，与 `:search` 同构）。
- 兼容映射（不报错，因为下游可能按别家枚举发）：`low/medium/high/xhigh/max/minimal/ultra/true` → `on`；
  `none/false/disabled` → `off`；其余未知 → `auto`。

---

## 7. 数据目录

```
<data>/                      ← --data，缺省 $WW3_DATA，再缺省 exe 所在目录（绝不回退 cwd）
├─ auths/                    ← 凭据（文件名即凭据标识，= --auth 参数 = core 的 account_uid）
│   └─ chatgpt-e688e82e135f.json
├─ logs/
│   └─ chatgpt.log           ← 日志（零 token 落盘：key/token/secret/password/authorization/cookie 全遮蔽）
├─ stats/                    ← 统计（W3-58 起目录名 stats，且平铺、不按日建目录）
│   ├─ plugin@chatgpt@<YYYYMMDD>.jsonl      ← 逐条流水（每行 fsync）
│   └─ plugin-daily@chatgpt@<YYYYMMDD>.json ← 按日聚合（可删，自动重建）
├─ images/                   ← images 命令缺省落盘目录
├─ cache/                    ← 磁盘缓存（--no-cache 可全关）
│   ├─ home.json             ← 首页 data-build + script src（TTL 30 分钟）
│   ├─ sentinel-<账号|anon>.json  ← 预取的 sentinel token（**读到即删**，最大 120 秒）
│   └─ fingerprint-<账号|anon>.json ← 升级预警基线（2×120 秒内才可用于放行缓存 token）
└─ config.json               ← 可选：proxy / tls_profile / identity / timeout / base_url
```

`config.json` 示例：

```json
{
  "proxy": "socks5h://127.0.0.1:1080",
  "tls_profile": "chrome_152",
  "identity": "codex",
  "timeout": 300
}
```

凭据格式与旧版 `wild-work.exe` 的 `auths/` 可互换（嵌套形 + `expiresAt` 为 Unix 秒）。

---

## 8. 作为 ww3 渠道插件

```bash
# 元数据
./chatgpt-cli.exe manifest --out manifest.json

# 方法自检（20 个方法逐个 ✓）
./chatgpt-cli.exe ping --data ./data

# core 的调用方式：stdin 一帧 invoke → 事件 + result → 退出
echo '{"v":1,"id":"r1","op":"invoke","method":"ping"}' | ./chatgpt-cli.exe call --data ./data
```

manifest：`id=chatgpt`、`kind=channel`、`execution={control:call, conversation:call, max_workers:4}`、
`capabilities.control` 15 项（**不声明 `systemone.decide` 与 `accounts.checkin`**）、
`capabilities.conversation=["chat.generate"]`。

模型命名空间前缀 `chatgpt/`，例如 `chatgpt/gpt-6`。

---

## 9. 退出码

| 码 | 名字 | 含义 | 可重试 |
|---|---|---|---|
| 0 | — | 成功 | — |
| 1 | `upstream_error` | 上游报错（含 `404 Model not found`，多半是 sentinel 质量不足） | ❌ |
| 2 | `usage_error` | 参数/用法错误（含 `413 input_too_large` / `message_length_exceeds_limit`） | ❌ |
| 3 | `auth_error` | 凭据失效（含生图被回「需要先登录」） | ❌ |
| 4 | `transient_rejection` | 风控拦截（`403 Unusual activity`） | ✅ |
| 5 | `stream_truncated` | 流被截断（未收到 `[DONE]`，**绝不伪造成功**） | ✅ |
| 6 | `rate_limited` | 限流（429） | ✅ |
| 7 | `not_proven` | 对抗算法验证未通过 | ❌ |

---

## 10. 已知限制

- **冷启动仍有 2~6 秒预检**：sentinel 一次性 token 的固有成本；热启动靠 `<data>/cache/` 里的
  预取 token 把 `sentinel_ms` 压到 0（实测）。
- **conduit 无法预取**：60 秒 TTL 且绑定 `conversation_id`，新会话才可预取，目前没做。
- **匿名不能生图**：上游明确回「需要先登录 ChatGPT」。
- **无 token 用量**：只能读 `limits_progress` 额度计数（`reason` 15 次/窗口、`image_gen` 6 次/日等）。
- **无工具调用**：上游 tool 走模型自主判断，客户端不能声明。
- **模型清单不可信**：`gpt-5-6` 会被静默折叠成 `gpt-6`，真实路由只有 `server_ste_metadata.model_slug` 能证实。
- **`conv-stop` 是异步的**：返回 `{"status":"ok"}` 不代表流已停，客户端仍要等自己的 SSE 结束。
- **`chat.generate` 的 `messages` 只取最后一个 user**：上游自己维护会话历史，core 不需要重放全量。
  详见 §12。

---

## 12. 「messages 只带当前一条」到底是什么意思

先说结论：**glm 和 chatgpt 都是这样做的**，两边的多轮上下文都靠服务端维护，客户端不重放历史。
差别只在于「怎么告诉服务端接到哪里」。

### 12.1 两边共同的做法：只发新增的这一条

```json
// chatgpt：conversation_id + parent_message_id 两个指针
{"action":"next",
 "conversation_id":"6ade9e1a-…",      // 哪条对话
 "parent_message_id":"6de14eb3-…",   // 接在哪条消息后面
 "messages":[{"author":{"role":"user"},
              "content":{"content_type":"text","parts":["再加 3 呢？"]}}]}
```

```go
// glm（chatglm-cli/internal/glm/api.go ChatBody）：只有一个 conversation_id
// ChatOpt.Prompt 注释：「只带当前这一条消息：多轮上下文由服务端按 CID 维护」
{"assistant_id":"…", "conversation_id":"<24 位 hex>",
 "messages":[{"role":"user","content":[{"type":"text","text":"再加 3 呢？"}]}]}
```

**关键区别**：chatgpt 多一个 `parent_message_id`。因为 chatgpt 的会话是**树**
（可以 edit 重问、可以从中间分支），`conversation_id` 只能定位到树，
`parent_message_id` 才定位到具体那条分支。glm 是**线**，`conversation_id` 就够。

### 12.2 这对 ww3 / core 意味着什么

| 影响 | 说明 |
|---|---|
| 请求体积 | 100 轮的对话，第 101 轮请求仍是 1 条消息（几百字节），不是几 MB |
| core 不能自己拼历史 | core 若把 `messages` 全量重放，上游会把同一段话算两遍（或直接报错） |
| 上下文不可能不一致 | 客户端没能力漏带/篡改历史（服务端有权威副本） |
| chatgpt 多一个坑 | `--parent` 填错 → 模型看不到上一轮（**包括上一轮生成的图**） |
| glm 少一个坑 | 只需 `conversation_id`，没有分支概念 |
| 图片跟着服务端走 | 第 2 轮不必重传第 1 轮的参考图，`parent_message_id` 指对了模型就能看到 |
| **parent 可以不传** | 不给 `--parent` 时自动回查 `current_node`（树叶子），见 §12.4 |

**匿名通道是例外**：`/backend-anon/conversation` 没有 `conversation_id` 概念（匿名无会话），
所以匿名**不支持多轮**，每次都是全新对话。

### 12.3 CLI 侧怎么用

`chat` 的 `meta` 事件回传 `conversation_id` 与 `message_id`（后者是**上一轮 assistant** 的 ID，
不是自己刚发的那条），续聊时分别传给 `--cid` 与 `--parent`：

```bash
./chatgpt-cli.exe chat --auth chatgpt-xxx --prompt "1+1=?"
# → meta: {"conversation_id":"6ade9e1a-…","message_id":"6de14eb3-…"}

./chatgpt-cli.exe chat --auth chatgpt-xxx \
  --cid 6ade9e1a-… --parent 6de14eb3-… --prompt "再加 3 呢？"
```

`chat.generate`（IPC 形态）同理：`params.conversation_id` + `params.parent_message_id`，
`messages` 只需最后一条 user 消息。

### 12.4 `--parent` 可以不传（自动取当前分支叶子）

**首次对话**不需要 parent（内部就是哨兵 `client-created-root`）；
**追问**时才需要，但 CLI 支持自动推断：

```bash
# 首次：不必给 --parent
./chatgpt-cli.exe chat --auth chatgpt-xxx --prompt "1+1=?"
# → result: {"conversation_id":"6ade9e1a-…","message_id":"6de14eb3-…","parent_auto":false,"parent_message_id":"client-created-root"}

# 追问：只给 --cid，parent 自动取
./chatgpt-cli.exe chat --auth chatgpt-xxx --cid 6ade9e1a-… --prompt "再加 3 呢？"
# → result: {"parent_auto":true,"parent_message_id":"6de14eb3-…"}
```

**怎么取的**（`internal/cgpt/conv.go` 的 `ConvTip`，三级降级）：

| 级 | 来源 | 说明 |
|---|---|---|
| 1 | `current_node` | 上游直接给的**树叶子**，最准（分支/重问/改图后仍对） |
| 2 | `mapping.children` | `current_node` 为空时沿子节点走到叶子（单数端点才有 mapping） |
| 3 | 最后一条可见 assistant | 无 mapping 又无 current_node 的兼容情形 |

代价是一次**零配额**的 `GET /backend-api/conversations/<cid>`（约 0.3~1 秒）。
查询失败**不报错**，降级为 `client-created-root`（本轮成为新分支）并发 `warn` 事件。

显式传 `--parent` 时**不做这次查询**（少一次往返，且能用它指定任意分支）。

也可以先问 `conv-show` / `conv-history` 拿提示（两者 result 都带 `parent_tip`）：

```bash
./chatgpt-cli.exe conv-show --auth chatgpt-xxx --cid 6ade9e1a-…
# → {"current_node":"6de14eb3-…","parent_tip":"6de14eb3-…","messages":2,...}
```

**有没有「按 cid 拿树状结构」的 API**：有，但要区分两个端点（实测）：

| 端点 | 返回 |
|---|---|
| `GET /backend-api/conversation/<cid>`（单数） | **`mapping` 树**：每个节点 `{id,parent,children,message}`，根是 `client-created-root` |
| `GET /backend-api/conversations/<cid>`（复数） | **`messages` 线性数组** + `page_info` + `current_node`（`mapping` 为 null） |

两者都带 `current_node`（树叶子），所以**只要 parent 的话不需要树**——
但要在分支间自由切换（比如回到某个历史节点重问），就得读单数端点的 `mapping`。
CLI 的 `raw` 逃生门可以直接看：

```bash
./chatgpt-cli.exe raw --auth chatgpt-xxx --method GET \
  --path "/backend-api/conversation/6ade9e1a-…" | jq '.data.json.mapping'
```

---

## 11. 开发

```bash
go build ./...          # 编译
go test ./...           # 单测（citation filter 等）
go vet ./...
```

目录：

```
cmd/chatgpt/main.go          入口（只有 os.Exit(cli.Main(os.Args[1:]))）
vendor/github.com/wild-work3/ww3-protocol/   ww3 契约依赖（go mod vendor 产物，随仓提交）
internal/sentinel/           对抗算法：pow.go（FNV-1a）+ vm.go（dx 虚拟机，34 opcode）+ hostenv.go
internal/cgpt/               上游内核：transport/cred/sentinel/sse/chat/upload/conv/account/client/citation/util
internal/channel/            IPC 桥接：manifest + registry + chatgen + ops（控制面）
internal/cli/                命令层：cli/register/cmd_channel/cmd_chat/cmd_conv/cmd_info/cmd_raw/helpers
```

**关键约束**：`call` 与便利命令走**同一份 registry**，不存在「CLI 专用捷径」
——CLI 跑通即等于协议跑通（`images` 命令就是 spawn 自身 `call` 子进程）。

---

## 12. 项目仓库与参考文档

四个 ww3 仓库各自独立；本插件只需克隆本仓即可构建，下面的仓库仅供集成、查契约和自检：

- [主程序 wild-work3](https://github.com/wild-work3/wild-work3)：gateway / core 与官方样板插件。
- [协议契约 ww3-protocol](https://github.com/wild-work3/ww3-protocol)：[插件协议](https://github.com/wild-work3/ww3-protocol/blob/main/docs/PLUGIN_PROTOCOL.md)、[CLI 契约](https://github.com/wild-work3/ww3-protocol/blob/main/docs/PLUGIN_CLI.md)、Schema 及样例。
- [插件市场 ww3-ext-registry](https://github.com/wild-work3/ww3-ext-registry)：注册文件；手动安装不依赖市场。
- [契约验证工具 ww3-conformance](https://github.com/wild-work3/ww3-conformance)：独立插件自检 CLI，可选择使用。

本仓随附 [`docs/协议.md`](docs/协议.md)（上游事实）与 [`docs/对齐评估.md`](docs/对齐评估.md)（与其他渠道的功能比较）。
早期工作区 `../ref/chatgpt2api-*.md` 是**不随独立仓发布的内部取证资料**，请勿把它当作构建或使用本插件的前置条件。
