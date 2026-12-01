// ChatGPT dashboard 面板前端：只读会话列表 → 历史 → 导出 markdown。
// 面板跑在 iframe 内（gateway 反代 /ext/<id>/*），文档资源用相对路径；
// 会话数据来自本插件 serve 的 /api/convs（同源 fetch），不经宿主管理面。
const $$ = (sel) => document.querySelector(sel);
const $$all = (sel) => Array.from(document.querySelectorAll(sel));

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

// ---------- 列表视图 ----------
let convs = [];

async function loadList() {
  showErr('');
  const body = $$('#listBody');
  body.innerHTML = '<div class="empty">正在加载…</div>';
  try {
    const data = await api('/api/convs');
    convs = data.convs || [];
    renderList();
  } catch (e) { showErr(e.message); body.innerHTML = '<div class="empty">加载失败</div>'; }
}

function renderList() {
  const body = $$('#listBody');
  const grep = ($$('#grep').value || '').trim();
  const items = convs.filter((it) => !grep || (it.title || '').includes(grep));
  if (!items.length) { body.innerHTML = '<div class="empty">' + (convs.length ? '无匹配会话' : '暂无会话') + '</div>'; return; }
  body.innerHTML = items.map((it) => `
    <div class="conv-card" data-id="${esc(it.id)}">
      <div class="conv-main">
        <div class="conv-title">${esc(it.title || '(无标题)')}</div>
        ${it.snippet ? `<div class="conv-snippet">${esc(it.snippet)}</div>` : ''}
      </div>
      <div class="conv-meta">${fmtTime(it.update_time || it.create_time)}</div>
    </div>`).join('');
  $$all('.conv-card').forEach((c) => c.addEventListener('click', () => openConv(c.dataset.id)));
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
    const data = await api('/api/convs/' + encodeURIComponent(id));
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
$$('#btnRefresh').addEventListener('click', loadList);
$$('#grep').addEventListener('input', renderList);
$$('#btnBack').addEventListener('click', backToList);
$$('#btnExport').addEventListener('click', exportMarkdown);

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

loadList();