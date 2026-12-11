/* MusicFlag 前端共享工具层（core）
 * 纯函数 / 常量 / DOM 浮层，不持有页面级状态；由 index.html 内联模块 import。
 * 注意：动态 import 路径相对本文件（js/），vendor 在上一级目录。
 */
/* ===== SVG 图标（§4.6：内联 SVG，禁止 emoji / 外链） ===== */
export const ICONS = {
  home: '<path d="M3.5 11.5 12 4l8.5 7.5"/><path d="M5.5 10.5V20h13v-9.5"/>',
  list: '<path d="M4 6h16"/><path d="M4 12h16"/><path d="M4 18h10"/>',
  tasks: '<rect x="5" y="4" width="14" height="16" rx="2"/><path d="M9 4V2.8h6V4"/><path d="M9 11.5l2.2 2.2 4.3-4.2"/>',
  settings: '<path d="M4 7h16"/><path d="M4 17h16"/><circle cx="9" cy="7" r="2.2"/><circle cx="15" cy="17" r="2.2"/>',
  scan: '<path d="M4 10v4"/><path d="M8 7v10"/><path d="M12 4v16"/><path d="M16 7v10"/><path d="M20 10v4"/>',
  refresh: '<path d="M20.5 12a8.5 8.5 0 1 1-2.6-6.1"/><path d="M20.5 3.8v3.4h-3.4"/>',
  folder: '<path d="M3.5 6.5a2 2 0 0 1 2-2h4.2l2 2h6.8a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2h-13a2 2 0 0 1-2-2z"/>',
  clock: '<circle cx="12" cy="12" r="8.5"/><path d="M12 7.5V12l3 2"/>',
  tag: '<path d="M4 11.8V5a1 1 0 0 1 1-1h6.8a1 1 0 0 1 .7.3l7.2 7.2a1 1 0 0 1 0 1.4l-6.8 6.8a1 1 0 0 1-1.4 0L4.3 12.5a1 1 0 0 1-.3-.7z"/><circle cx="8.5" cy="8.5" r="1.2"/>',
  cpu: '<rect x="6" y="6" width="12" height="12" rx="2"/><rect x="10" y="10" width="4" height="4"/><path d="M9 2.5V6M15 2.5V6M9 18v3.5M15 18v3.5M2.5 9H6M2.5 15H6M18 9h3.5M18 15h3.5"/>',
  check: '<path d="M5 12.5l4.5 4.5L19 7.5"/>',
  alert: '<path d="M12 4.2 2.9 19.5a.8.8 0 0 0 .7 1.2h16.8a.8.8 0 0 0 .7-1.2L12 4.2z"/><path d="M12 10v4.5"/><path d="M12 17.6h.01"/>',
  trash: '<path d="M4.5 7h15"/><path d="M9.5 7V4.8h5V7"/><path d="M6.5 7l.8 12.5a1.5 1.5 0 0 0 1.5 1.4h6.4a1.5 1.5 0 0 0 1.5-1.4L17.5 7"/><path d="M10 10.5v6.5M14 10.5v6.5"/>',
  moon: '<path d="M20 13.6A8.2 8.2 0 1 1 10.4 4a6.6 6.6 0 0 0 9.6 9.6z"/>',
  sun: '<circle cx="12" cy="12" r="4"/><path d="M12 2.8v2M12 19.2v2M2.8 12h2M19.2 12h2M5.1 5.1l1.4 1.4M17.5 17.5l1.4 1.4M18.9 5.1l-1.4 1.4M6.5 17.5l-1.4 1.4"/>',
  monitor: '<rect x="3" y="4.5" width="18" height="12.5" rx="2"/><path d="M9 20.5h6M12 17v3.5"/>',
  note: '<path d="M9.5 16.2V5.4l8.5-1.9v10.6"/><circle cx="7" cy="18.4" r="2.6"/><circle cx="15.5" cy="16.2" r="2.6"/>',
  noteBeam: '<path d="M6.3 16.4V5.8l11.2-2.6v10.2"/><circle cx="4" cy="17.4" r="2.5"/><circle cx="15.2" cy="14.4" r="2.5"/>',
  noteFlag: '<path d="M10.5 17V4.5"/><path d="M10.5 4.5c2.6.9 4.6 2.6 5.2 5.2"/><circle cx="8" cy="17.4" r="2.4"/>',
  waveform: '<path d="M3 12h2.5"/><path d="M8 8.5v7"/><path d="M12 5v14"/><path d="M16 8.5v7"/><path d="M18.5 12H21"/>',
  info: '<circle cx="12" cy="12" r="8.5"/><path d="M12 11v5"/><path d="M12 8h.01"/>',
  close: '<path d="M6 6l12 12M18 6 6 18"/>',
  mood: '<circle cx="12" cy="12" r="8.5"/><path d="M8.8 14a3.8 3.8 0 0 0 6.4 0"/><path d="M9.3 9.5h.01"/><path d="M14.7 9.5h.01"/>',
  globe: '<circle cx="12" cy="12" r="8.5"/><path d="M3.5 12h17"/><path d="M12 3.5c2.6 2.3 4 5.2 4 8.5s-1.4 6.2-4 8.5c-2.6-2.3-4-5.2-4-8.5s1.4-6.2 4-8.5z"/>',
  lock: '<rect x="5" y="11" width="14" height="9" rx="2"/><path d="M8 11V7.5a4 4 0 0 1 8 0V11"/>',
  unlock: '<rect x="5" y="11" width="14" height="9" rx="2"/><path d="M8 11V7.5a4 4 0 0 1 7.7-1.5"/>',
  chevL: '<path d="M14.5 5.5 8 12l6.5 6.5"/>',
  chevR: '<path d="M9.5 5.5 16 12l-6.5 6.5"/>',
  pause: '<rect x="7" y="5" width="3.5" height="14" rx="1"/><rect x="13.5" y="5" width="3.5" height="14" rx="1"/>',
  play: '<path d="M7.5 5.5v13l10.5-6.5z"/>',
  stop: '<rect x="6.5" y="6.5" width="11" height="11" rx="1.5"/>',
  bell: '<path d="M6 10a6 6 0 0 1 12 0c0 4 1.5 5.5 2.5 6.5H3.5C4.5 15.5 6 14 6 10z"/><path d="M10 19.5a2.2 2.2 0 0 0 4 0"/>'
};
export const icon = (name, size = 16) => `<svg width="${size}" height="${size}" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${ICONS[name] || ICONS.info}</svg>`;
export const emptyArt = () => `<span class="empty-art">
  <svg width="40" height="40" viewBox="0 0 24 24" fill="none" stroke="url(#mf-empty-grad)" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M9.5 16.2V5.4l8.5-1.9v10.6"/><circle cx="7" cy="18.4" r="2.6"/><circle cx="15.5" cy="16.2" r="2.6"/></svg>
  <svg width="40" height="40" viewBox="0 0 24 24" fill="none" stroke="url(#mf-empty-grad)" stroke-width="1.75" stroke-linecap="round" aria-hidden="true"><path d="M3 12h2.5"/><path d="M8 8.5v7"/><path d="M12 5v14"/><path d="M16 8.5v7"/><path d="M18.5 12H21"/></svg>
</span>`;
export const emptyState = (title, hint) => `<div class="empty">${emptyArt()}<b>${esc(title)}</b><span>${esc(hint)}</span></div>`;

export let trimPromise = (async () => {
  try {
    // SDK 仅在 fnOS 桌面宿主内可用；缺失时（如独立调试）其余功能不受影响
    const { TrimApp } = await import('../vendor/trim-web-app.esm.js');
    return new TrimApp();
  } catch (e) { return null; }
})();

export const codeLabels = {
  instrumental:'纯音乐', vocal:'有声音乐', piano:'钢琴', strings:'弦乐', guitar:'吉他弹拨',
  wind:'管乐', flute:'笛', electronic:'电子合成', percussion:'打击乐', orchestra:'管弦合奏', other:'其他',
  relaxed:'舒缓放松', neutral:'平静中性', happy:'欢快', sad:'忧伤', energetic:'激昂动感',
  zh:'中文', yue:'粤语', en:'英语', ja:'日语', ko:'韩语', slow:'舒缓抒情', mid:'平稳中速', upbeat:'明快节奏'
};
export function dimLabel(field, code) {
  if (code === 'other') return field === 'language' ? '其他语言' : '其他乐器';
  if (field === 'rhythm' && code === 'energetic') return '强劲动感';
  return codeLabels[code] || code || '';
}
// [Go time.Weekday 值, 显示名]，行序按周一 → 周日
export const weekdays = [[1,'周一'],[2,'周二'],[3,'周三'],[4,'周四'],[5,'周五'],[6,'周六'],[0,'周日']];
// 五维改判字典：字段、中文名与候选码（改判弹窗共用，与后端封闭字典一致）
export const DIMS = [
  {field:'music_type', label:'类型', codes:['instrumental','vocal']},
  {field:'instrument', label:'乐器',    codes:['piano','strings','guitar','wind','flute','electronic','percussion','orchestra','other']},
  {field:'mood',       label:'情绪',    codes:['relaxed','neutral','happy','sad','energetic']},
  {field:'language',   label:'语言',    codes:['zh','yue','en','ja','ko','other']},
  {field:'rhythm',     label:'节奏',    codes:['slow','mid','upbeat','energetic']}
];
// 与后端 ManagedGenreValues 一致，禁止把程序管理标签添加到“其它”。
export const managedGenres = new Set();
DIMS.forEach(d => d.codes.forEach(c => managedGenres.add(dimLabel(d.field, c))));
export const isManagedOtherGenre = value => value.startsWith('MC-') || managedGenres.has(value);
export const nf = new Intl.NumberFormat('zh-CN');

// 错误响应统一为 JSON {"error": msg}（main.go failJSON/writeJSON）；兼容旧纯文本错误体
export async function errText(r) {
  const t = await r.text();
  try { const j = JSON.parse(t); if (j && j.error) return j.error; } catch (e) {}
  // 非 JSON 响应体（统一网关/nginx 的 HTML 错误页）不原样展示，转为简短提示（GUI规范 §5.8）
  if (/^\s*</.test(t)) {
    if (r.status === 401 || r.status === 403) return `请求被网关拒绝（HTTP ${r.status}），可能是飞牛登录状态已失效，请刷新页面或重新登录飞牛后重试`;
    if (r.status >= 500) return `服务暂时不可用（HTTP ${r.status}），请稍后重试`;
    return `请求失败（HTTP ${r.status}）`;
  }
  return t;
}
export async function getJSON(url) {
  const r = await fetch(url); if (!r.ok) throw new Error(await errText(r));
  const st = r.headers.get('X-DB-State'); if (st) window.__dbState = st; // 数据库休眠态标记（GUI规范 §6.2 v1.99）
  return r.json();
}
export async function postJSON(url, body) {
  const r = await fetch(url, {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify(body)});
  if (!r.ok) throw new Error(await errText(r)); return r.json();
}
export function esc(s) { return String(s || '').replace(/[&<>"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c])); }
// 复制文本到剪贴板：iframe / 非安全上下文下 Clipboard API 可能不可用，回退 execCommand
export async function copyText(text) {
  if (navigator.clipboard && window.isSecureContext) {
    try { await navigator.clipboard.writeText(text); return; } catch (e) {}
  }
  const ta = document.createElement('textarea');
  ta.value = String(text);
  ta.setAttribute('readonly', '');
  ta.style.cssText = 'position:fixed;top:-1000px;left:-1000px;opacity:0';
  document.body.appendChild(ta);
  ta.select();
  ta.setSelectionRange(0, ta.value.length);
  let ok = false;
  try { ok = document.execCommand('copy'); } finally { ta.remove(); }
  if (!ok) throw new Error('copy failed');
}
// 后端 candidates 以 JSON 字符串返回，解析失败时按空对象处理
export function parseJSONObject(value) {
  if (!value) return {};
  if (typeof value === 'object') return value;
  try { const parsed = JSON.parse(value); return parsed && typeof parsed === 'object' ? parsed : {}; } catch (e) { return {}; }
}
export function fmtDuration(sec) {
  if (sec <= 0) return '-';
  const h = Math.floor(sec/3600), m = Math.round(sec%3600/60);
  return h ? `${h}小时${m}分` : `${m}分`;
}

/* ===== Toast / Modal / 按钮加载态（§5.8，替代原生 alert/confirm） ===== */
// 通知历史（§6.6 v1.89）：toast 同步记录进内存环形缓冲，供通知浮钮回看。
// 仅前端内存态，刷新即清空，不请求服务端。
export const toastLog = [];
const TOAST_LOG_MAX = 50;
const toastListeners = new Set();
export function onToast(fn) { toastListeners.add(fn); }
export function clearToastLog() { toastLog.length = 0; }

export function toast(msg, type = 'info') {
  const wrap = document.getElementById('toasts');
  const el = document.createElement('div');
  const cls = ({success:'success', error:'error', warn:'warn'})[type] || 'info';
  el.className = 'toast toast-' + cls;
  el.setAttribute('role', type === 'error' ? 'alert' : 'status');
  const icName = type === 'success' ? 'check' : (type === 'error' || type === 'warn') ? 'alert' : 'info';
  el.innerHTML = `<span class="toast-ic">${icon(icName, 16)}</span><span class="toast-msg">${esc(msg)}</span>` +
    `<button type="button" class="toast-x" aria-label="关闭提示">${icon('close', 14)}</button>`;
  const remove = () => el.remove();
  el.querySelector('.toast-x').addEventListener('click', remove);
  let timer = setTimeout(remove, type === 'error' ? 6000 : 4000);
  el.addEventListener('mouseenter', () => clearTimeout(timer));
  el.addEventListener('mouseleave', () => { timer = setTimeout(remove, 1500); });
  wrap.appendChild(el);
  const entry = {type: cls, msg: String(msg), at: Date.now()};
  toastLog.unshift(entry);
  if (toastLog.length > TOAST_LOG_MAX) toastLog.length = TOAST_LOG_MAX;
  toastListeners.forEach(fn => { try { fn(entry); } catch (e) {} });
}
export function openModal({title, body, confirmText = '确定', cancelText = '取消', danger = false} = {}) {
  return new Promise(resolve => {
    const prev = document.activeElement;
    const ov = document.createElement('div');
    ov.className = 'modal-overlay';
    ov.innerHTML = `<div class="modal" role="dialog" aria-modal="true">
      <h3>${esc(title)}</h3><div class="modal-body"></div>
      <div class="modal-actions">
        <button type="button" class="btn-ghost m-cancel">${esc(cancelText)}</button>
        <button type="button" class="${danger ? 'danger-solid' : 'primary'} m-ok">${esc(confirmText)}</button>
      </div></div>`;
    ov.querySelector('.modal-body').textContent = body;
    const modal = ov.querySelector('.modal');
    const cancelBtn = ov.querySelector('.m-cancel');
    const okBtn = ov.querySelector('.m-ok');
    const done = v => {
      document.removeEventListener('keydown', onKey, true);
      ov.remove();
      if (prev && prev.focus) prev.focus();
      resolve(v);
    };
    const onKey = e => {
      if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); done(false); return; }
      if (e.key !== 'Tab') return;
      const focusables = [...modal.querySelectorAll('button')];
      const i = focusables.indexOf(document.activeElement);
      e.preventDefault();
      const next = focusables[(i + (e.shiftKey ? focusables.length - 1 : 1) + focusables.length) % focusables.length];
      next.focus();
    };
    document.addEventListener('keydown', onKey, true);
    ov.addEventListener('mousedown', e => { if (e.target === ov) done(false); });
    cancelBtn.addEventListener('click', () => done(false));
    okBtn.addEventListener('click', () => done(true));
    document.body.appendChild(ov);
    cancelBtn.focus();
  });
}
/* 任务失败日志：按任务时间窗读取 error.log（含轮转历史 .1）中的失败明细 */
export async function openTaskLogModal(taskId) {
  const pageSize = 500;
  const prev = document.activeElement;
  const ov = document.createElement('div');
  ov.className = 'modal-overlay modal-top';
  ov.innerHTML = `<div class="modal log-modal" role="dialog" aria-modal="true">
    <div class="log-head"><h3>任务 #${taskId} 失败日志</h3><span class="log-sub"></span></div>
    <button type="button" class="btn-ghost log-more l-more" hidden>加载更早日志</button>
    <div class="log-body"></div>
    <div class="modal-actions">
      <button type="button" class="btn-ghost l-refresh">${icon('refresh', 14)}刷新</button>
      <button type="button" class="primary l-close">关闭</button>
    </div></div>`;
  const body = ov.querySelector('.log-body');
  const sub = ov.querySelector('.log-sub');
  const more = ov.querySelector('.l-more');
  const refresh = ov.querySelector('.l-refresh');
  let loadedCount = 0;
  let loading = false;
  const done = () => {
    document.removeEventListener('keydown', onKey, true);
    ov.remove();
    if (prev && prev.focus) prev.focus();
  };
  const onKey = e => {
    if (e.key !== 'Escape') return;
    e.preventDefault(); e.stopPropagation(); done();
  };
  const lineHTML = l => `<div class="log-row">
    <span class="log-ts">${esc(l.ts)}</span>
    <span class="log-seq">#${l.seq}</span>
    <span class="log-main"><span class="log-path" title="${esc(l.path)}">${esc(l.path)}</span>
    <span class="log-err">${esc(l.error)}</span></span></div>`;
  const updateSub = res => {
    sub.textContent = `共 ${res.count} 条 · 已加载 ${loadedCount} 条 · ${res.files.join(' + ')}`;
  };
  const render = async () => {
    if (loading) return;
    loading = true;
    refresh.disabled = true;
    more.hidden = true;
    body.innerHTML = '<div class="log-empty">读取中…</div>';
    try {
      const res = await getJSON(`api/logs?task_id=${taskId}&limit=${pageSize}&offset=0`);
      loadedCount = res.lines ? res.lines.length : 0;
      if (!loadedCount) {
        sub.textContent = '';
        body.innerHTML = '<div class="log-empty">未找到该任务的失败日志。<br>日志可能已随轮转被覆盖，或失败发生在日志记录上线之前。</div>';
        return;
      }
      updateSub(res);
      body.innerHTML = res.lines.map(lineHTML).join('');
      more.hidden = !res.has_more;
      body.scrollTop = body.scrollHeight;
    } catch (err) {
      sub.textContent = '';
      body.innerHTML = `<div class="log-empty">读取失败：${esc(err.message)}</div>`;
    } finally {
      loading = false;
      refresh.disabled = false;
    }
  };
  const loadMore = async () => {
    if (loading || more.hidden) return;
    loading = true;
    more.disabled = true;
    refresh.disabled = true;
    const oldHeight = body.scrollHeight;
    const oldTop = body.scrollTop;
    try {
      const res = await getJSON(`api/logs?task_id=${taskId}&limit=${pageSize}&offset=${loadedCount}`);
      const lines = res.lines || [];
      if (lines.length) {
        body.insertAdjacentHTML('afterbegin', lines.map(lineHTML).join(''));
        loadedCount += lines.length;
        body.scrollTop = body.scrollHeight - oldHeight + oldTop;
      }
      more.hidden = !res.has_more;
      updateSub(res);
    } catch (err) {
      toast(`读取更早日志失败：${err.message}`, 'error');
    } finally {
      loading = false;
      more.disabled = false;
      refresh.disabled = false;
    }
  };
  ov.addEventListener('mousedown', e => { if (e.target === ov) done(); });
  ov.querySelector('.l-close').addEventListener('click', done);
  refresh.addEventListener('click', render);
  more.addEventListener('click', loadMore);
  document.addEventListener('keydown', onKey, true);
  document.body.appendChild(ov);
  await render();
  ov.querySelector('.l-close').focus();
}
export function setBtnLoading(btn, text) {
  btn.dataset.orig = btn.innerHTML;
  btn.innerHTML = `<span class="spinner"></span><span>${esc(text)}</span>`;
  btn.disabled = true;
}
export function clearBtnLoading(btn) {
  btn.innerHTML = btn.dataset.orig || btn.innerHTML;
  delete btn.dataset.orig;
  btn.disabled = false;
}
