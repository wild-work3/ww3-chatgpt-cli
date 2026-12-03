// ChatGPT dashboard 面板前端：只读会话列表 → 历史 → 导出 markdown。
// 面板跑在 iframe 内（gateway 反代 /ext/<id>/*），文档资源用相对路径；
// 会话数据来自本插件 serve 的 /api/convs（同源 fetch），不经宿主管理面。
const $$ = (sel) => document.querySelector(sel);
const $$all = (sel) => Array.from(document.querySelectorAll(sel));

// api 发起同源请求（相对路径）。
//
// **路径必须相对文档，不能用根绝对路径**（W3-61 红线）：面板被 gateway 反代到
// `/ext/<id>/`，`fetch('/api/xxx')` 会发到**宿主 origin 的** `/api/xxx`（404），
// 而不是插件的 `/ext/<id>/api/xxx`。写 `/api/` 时用 curl 直连网关看着是好的，
// 但浏览器里一跳 iframe 就全 404 —— 这个坑很容易误判成“后端坏了”。
async function api(path) {
  const r = await fetch(path, { credentials: 'same-origin' });
  const data = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(data.error || path + ' 请求失败');
  return data;
}

function esc(s) { return String(s == null ? '' : s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c])); }
function fmtTime(s) { if (!s) return ''; const d = new Date(s); return isNaN(d) ? s : d.toLocaleString('zh-CN'); }

function showErr(msg) {
  const box = $$('#errBox');
  if (msg) { box.textContent = msg; box.classList.remove('hidden'); }
  else box.classList.add('hidden');
}

// ---------- 账号切换 ----------
// 会话是**账号级**数据：不同账号看到的是各自上游的会话，所以要显式选账号（W3-80）。
// 只有一个账号时也渲染（否则用户不知道数据来自谁），只是没有了“切换”的悬念。
let accounts = [];
let authSel = '';   // 当前选中的凭据名（= core 的 RemoteUID）；'' = 未选/匿名

async function loadAccounts() {
  const wrap = $$('#acctPickWrap');
  const sel = $$('#acctPick');
  wrap.hidden = true;
  try {
    const data = await api('api/accounts');
    accounts = data.accounts || [];
  } catch (e) {
    // 取不到账号不影响其它功能（下面会带错），只把选择框隐藏
    accounts = [];
    return;
  }
  if (!accounts.length) return;
  // 只有匿名通道时不展示下拉框（没得选，且下方会明确提示匿名没有会话）
  const onlyAnon = accounts.length === 1 && accounts[0].anon;
  if (onlyAnon) return;
  // 保持已选项；默认选第一条非匿名（即真正能看会话的那个）
  if (!authSel || !accounts.some((a) => a.auth === authSel)) {
    authSel = (accounts.find((a) => !a.anon) || accounts[0]).auth;
  }
  sel.innerHTML = accounts.map((a) => {
    const label = a.anon ? '匿名通道' : a.name + (a.expired ? '（已过期）' : '');
    return `<option value="${esc(a.auth)}"${a.auth === authSel ? ' selected' : ''}>${esc(label)}</option>`;
  }).join('');
  wrap.hidden = false;
}

// qs 把当前选中的账号拼进查询串（空串则不带，退回插件默认优先级）。
function withAuth(path) {
  return authSel ? path + (path.includes('?') ? '&' : '?') + 'auth=' + encodeURIComponent(authSel) : path;
}

// ---------- 列表视图 ----------
// 分页状态（W3-84）：一次只拉一页，翻页再拉下一页，不再一次拉全量（旧实现串行翻页，
// 会话多的账号首屏要等十几秒）。grep 只在**当前页**内过滤——要全量搜索请逐页翻。
let convPage = { items: [], total: 0, offset: 0, limit: 20, hasPrev: false, hasNext: false };

async function loadList(offset) {
  showErr('');
  const body = $$('#listBody');
  body.innerHTML = '<div class="empty">正在加载…</div>';
  const off = offset || 0;
  try {
    const q = withAuth('api/convs') + '&offset=' + off + '&limit=' + convPage.limit;
    const data = await api(q);
    convPage = {
      items: data.items || [], total: data.total || 0,
      offset: data.offset || 0, limit: data.limit || convPage.limit,
      hasPrev: !!data.has_prev, hasNext: !!data.has_next,
    };
    renderList();
  } catch (e) { showErr(e.message); body.innerHTML = '<div class="empty">加载失败</div>'; renderPager(); }
}

function renderList() {
  const body = $$('#listBody');
  const grep = ($$('#grep').value || '').trim();
  const items = convPage.items.filter((it) => !grep || (it.title || '').includes(grep));
  body.innerHTML = items.length ? items.map((it) => `
    <div class="conv-card" data-id="${esc(it.id)}">
      <div class="conv-main">
        <div class="conv-title">${esc(it.title || '(无标题)')}</div>
        ${it.snippet ? `<div class="conv-snippet">${esc(it.snippet)}</div>` : ''}
      </div>
      <div class="conv-meta">${fmtTime(it.update_time || it.create_time)}</div>
    </div>`).join('') : `<div class="empty">${convPage.items.length ? '本页无匹配会话' : '暂无会话'}</div>`;
  $$all('.conv-card').forEach((c) => c.addEventListener('click', () => openConv(c.dataset.id)));
  renderPager();
}

// renderPager 渲染翻页条：只在真的有多页或已经翻过时显示，单页账号不占地方。
function renderPager() {
  const pager = $$('#pager');
  if (!pager) return;
  const { total, offset, limit, hasPrev, hasNext, items } = convPage;
  const pageNo = Math.floor(offset / limit) + 1;
  const pageMax = Math.max(1, Math.ceil(total / limit));
  if (total <= limit && !hasPrev) { pager.hidden = true; return; }
  pager.hidden = false;
  pager.innerHTML = `
    <button class="btn" id="btnPrev" ${hasPrev ? '' : 'disabled'}>← 上一页</button>
    <span class="pager-info">第 ${pageNo} / ${pageMax} 页 · 共 ${total} 条</span>
    <button class="btn" id="btnNext" ${hasNext ? '' : 'disabled'}>下一页 →</button>`;
  const prev = $$('#btnPrev'), next = $$('#btnNext');
  if (prev) prev.addEventListener('click', () => loadList(Math.max(0, offset - limit)));
  if (next) next.addEventListener('click', () => loadList(offset + limit));
  void items;
}

// ---------- 详情视图 ----------
let current = null;

async function openConv(id) {
  showErr('');
  $$('#listView').hidden = true;
  $$('#detailView').hidden = false;
  $$('#btnBack').hidden = false;
  $$('#detailTitle').textContent = '加载中…';
  $$('#detailMeta').textContent = '';
  const body = $$('#detailBody');
  body.innerHTML = '<div class="empty">正在加载…</div>';
  try {
    const data = await api(withAuth('api/convs/' + encodeURIComponent(id)));
    current = data;
    $$('#detailTitle').textContent = data.title || '(无标题)';
    $$('#detailMeta').textContent = `共 ${data.count} 轮 · ${data.conversation_id}`;
    if (!data.turns.length) { body.innerHTML = '<div class="empty">会话没有可读轮次</div>'; return; }
    body.innerHTML = data.turns.map((t, i) => {
      const r = t.reasoning ? `<div class="turn-r">${esc(t.reasoning)}</div>` : '';
      const search = t.search ? ' · 联网搜索' : '';
      const img = (t.images && t.images.length) ? ` · ${t.images.length} 张图` : '';
      const meta = (t.created_at && !isNaN(new Date(t.created_at * 1000))) ? new Date(t.created_at * 1000).toLocaleString('zh-CN') + search + img : (search || img) || '';
      return `<div class="turn">
        <div class="turn-q">${esc(t.user)}</div>
        ${r}
        <div class="turn-a">${esc(t.assistant || '(无回答)')}</div>
        ${meta ? `<div class="turn-meta">${esc(meta)}</div>` : ''}
      </div>`;
    }).join('');
  } catch (e) { showErr(e.message); body.innerHTML = '<div class="empty">加载失败</div>'; }
}

function backToList() {
  $$('#detailView').hidden = true;
  $$('#btnBack').hidden = true;
  $$('#listView').hidden = false;
}

// ---------- Markdown 导出 ----------
function toMarkdown(data) {
  const lines = [];
  lines.push('# ' + (data.title || 'ChatGPT 会话'));
  lines.push('');
  lines.push('> 导出时间：' + new Date().toLocaleString('zh-CN'));
  lines.push('');
  (data.turns || []).forEach((t, i) => {
    lines.push('## 第 ' + (i + 1) + ' 轮');
    lines.push('');
    lines.push('**用户：**');
    lines.push('');
    lines.push(t.user || '');
    lines.push('');
    if (t.reasoning) {
      lines.push('<details><summary>思考过程</summary>');
      lines.push('');
      lines.push(t.reasoning);
      lines.push('');
      lines.push('</details>');
      lines.push('');
    }
    lines.push('**助手：**');
    lines.push('');
    lines.push(t.assistant || '(无回答)');
    lines.push('');
    if (t.search) { lines.push('_（本轮触发联网搜索）_'); lines.push(''); }
  });
  return lines.join('\n');
}

function exportMarkdown() {
  if (!current) return;
  const md = toMarkdown(current);
  const name = (current.title || 'chatgpt-export').replace(/[\\/:*?"<>|]/g, '_') + '.md';
  const blob = new Blob([md], { type: 'text/markdown;charset=utf-8' });
  const a = document.createElement('a');
  a.href = URL.createObjectURL(blob);
  a.download = name;
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 1000);
}

// ---------- 事件绑定 ----------
$$('#btnRefresh').addEventListener('click', () => loadList(convPage.offset));
$$('#grep').addEventListener('input', renderList);
$$('#btnBack').addEventListener('click', backToList);
$$('#btnExport').addEventListener('click', exportMarkdown);
// 切换账号：会话列表与历史都变了，回到列表重新拉
$$('#acctPick').addEventListener('change', async (e) => {
  authSel = e.target.value;
  backToList();
  await loadList(0); // 换账号后从第一页开始（offset 属于旧账号的分页位置）
});

// 主题跟随：同源读宿主 localStorage，storage 事件自动跟随；message 兜底广播。
try {
  const t = JSON.parse(localStorage.getItem('ww3.theme') || '{}');
  if (t.mode || t.accent) {
    const dark = t.mode === 'dark' || (t.mode === 'auto' && !window.matchMedia('(prefers-color-scheme: light)').matches);
    document.documentElement.setAttribute('data-mode', dark ? 'dark' : 'light');
    document.documentElement.setAttribute('data-accent', t.accent || 'blue');
  }
} catch (_) {}
window.addEventListener('storage', (e) => {
  if (e.key !== 'ww3.theme') return;
  try { const t = JSON.parse(e.newValue || '{}');
    const dark = t.mode === 'dark' || (t.mode === 'auto' && !window.matchMedia('(prefers-color-scheme: light)').matches);
    document.documentElement.setAttribute('data-mode', dark ? 'dark' : 'light');
    document.documentElement.setAttribute('data-accent', t.accent || 'blue');
  } catch (_) {}
});
window.addEventListener('message', (ev) => {
  const d = ev.data || {};
  if (d.type === 'ww3-theme') {
    const dark = d.mode === 'dark' || (d.mode === 'auto' && !window.matchMedia('(prefers-color-scheme: light)').matches);
    document.documentElement.setAttribute('data-mode', dark ? 'dark' : 'light');
    if (d.accent) document.documentElement.setAttribute('data-accent', d.accent);
  }
});

// 先取账号（决定下拉框与后续请求带哪个 auth），再拉会话列表。
(async () => { await loadAccounts(); await loadList(0); })();