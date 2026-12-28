/* DaVault Self-Hosted Web Console — Wired to Go Backend API */
let token = localStorage.getItem('davault_token') || '';
let currentTab = 'files';
let folderView = 'FILES'; // 'FILES' | 'TRASH'
let currentPath = '/';
let stateFilter = 'ALL'; // 'ALL' | 'HOT' | 'COLD'
let searchTerm = '';
let activityMode = 'audit'; // 'audit' | 'jobs'
let webdavPrefix = '/dav';

let entriesCache = [];
let trashCache = [];
let backendsCache = [];
let rulesCache = [];
let selectedNodeId = null;
let inspectorOpen = true;
let checkedIds = new Set();
let lastPreviewOK = false;

const $ = (id) => document.getElementById(id);

const driverLabels = {
  telegram: 'Telegram',
  s3: 'S3 存储',
  onedrive: 'OneDrive',
  gdrive: 'Google Drive',
  webdav: '外部 WebDAV',
  localfs: '本地异盘',
};

const actionTitles = {
  LOGIN: '登录控制台',
  WEBDAV_PUT: 'WebDAV 写入文件',
  MKDIR: '新建目录',
  DELETE: '软删除移入回收站',
  MOVE: '移动或重命名',
  DOWNLOAD: '下载文件',
  RESTORE: '从历史版本恢复',
  EVICT: '释放本地空间',
  AUTO_EVICT: '自动释放冷文件',
  PIN: '修改保留本地状态',
  BACKUP_FLUSH: '手动打包备份',
  TRASH_RESTORE: '从回收站还原',
  GC_RUN: '清理回收站与重打包',
  VERIFY_SCRUB: '远端完整性巡检',
  SELF_HEAL: '损坏副本自动自愈',
  MANIFEST_BACKUP: '加密索引快照备份',
  BARE_METAL_RECOVERY: '裸机灾备重建索引',
  OPS_POLICY_UPDATE: '更新自动化运维策略',
};

function initTheme() {
  applyTheme(localStorage.getItem('davault_theme') || 'light');
}

function applyTheme(theme) {
  const isDark = theme === 'dark';
  if (isDark) document.documentElement.setAttribute('data-theme', 'dark');
  else document.documentElement.removeAttribute('data-theme');
  const moon = $('theme-icon-moon');
  const sun = $('theme-icon-sun');
  if (moon && sun) {
    moon.classList.toggle('hidden', isDark);
    sun.classList.toggle('hidden', !isDark);
  }
  localStorage.setItem('davault_theme', isDark ? 'dark' : 'light');
}

function showToast(msg, type = 'ok') {
  const el = $('toast');
  el.textContent = msg;
  el.className = `toast ${type}`;
  el.classList.remove('hidden');
  clearTimeout(window.__toastTimer);
  window.__toastTimer = setTimeout(() => el.classList.add('hidden'), 3400);
}

function fmtBytes(bytes) {
  if (!bytes || bytes <= 0) return '0 B';
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let i = 0;
  let n = bytes;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i += 1; }
  return `${n.toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
}

function fmtTime(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const pad = (x) => String(x).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function esc(s) {
  return String(s ?? '').replace(/[&<>"']/g, (ch) => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
  })[ch]);
}

function fileIconSvg(name, isDir) {
  if (isDir) {
    return `<svg class="ico file-ico" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"></path></svg>`;
  }
  const lower = String(name || '').toLowerCase();
  if (/\.(png|jpg|jpeg|webp|heic|dng|raw|gif)$/.test(lower)) {
    return `<svg class="ico file-ico" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5"><rect x="3" y="4" width="18" height="16" rx="2"></rect><circle cx="8.5" cy="9.5" r="1.5"></circle><path d="M21 16l-5-5L5 20"></path></svg>`;
  }
  if (/\.(zip|tar|gz|zst|7z|rar|dmg)$/.test(lower)) {
    return `<svg class="ico file-ico" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5"><path d="M21 8v11a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8"></path><rect x="1" y="3" width="22" height="5" rx="1"></rect><path d="M10 12h4"></path></svg>`;
  }
  return `<svg class="ico file-ico" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"></path><path d="M14 2v6h6M8 13h8M8 17h5"></path></svg>`;
}

function replicaChips(replicas) {
  if (!replicas || replicas.length === 0) return '<span class="muted small">等待同步</span>';
  return replicas.map((r) => {
    const cls = r.sync_state === 'SYNCED' ? 'ok' : (r.sync_state === 'FAILED' ? 'err' : 'warn');
    const sym = r.sync_state === 'SYNCED' ? '✓' : (r.sync_state === 'FAILED' ? '✗' : '…');
    return `<span class="chip ${cls}">${esc(r.backend_name)} ${sym}</span>`;
  }).join('');
}

async function api(url, opts = {}) {
  const headers = Object.assign({}, opts.headers || {});
  if (token) headers['Authorization'] = `Bearer ${token}`;
  if (opts.body && typeof opts.body !== 'string' && !(opts.body instanceof Blob)) {
    headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(opts.body);
  }
  const resp = await fetch(url, Object.assign({}, opts, { headers }));
  if (resp.status === 401 && url !== '/api/v1/auth/login') {
    logout();
    throw new Error('登录已过期，请重新登录');
  }
  const data = await resp.json().catch(() => ({}));
  if (!resp.ok) throw new Error(data.error || `请求失败（${resp.status}）`);
  return data;
}

function showLogin() {
  $('login-view').classList.remove('hidden');
  $('app-view').classList.add('hidden');
}

function showApp(user) {
  $('login-view').classList.add('hidden');
  $('app-view').classList.remove('hidden');
  const uname = user?.username || 'admin';
  $('current-user').textContent = uname;
  $('account-avatar').textContent = uname.slice(0, 1).toUpperCase();
}

function logout() {
  token = '';
  localStorage.removeItem('davault_token');
  showLogin();
}

async function bootstrap() {
  initTheme();
  if (!token) { showLogin(); return; }
  try {
    const me = await api('/api/v1/auth/me');
    webdavPrefix = me.webdav_prefix || '/dav';
    showApp(me.user);
    await refreshAll();
  } catch {
    showLogin();
  }
}

async function switchTab(tab) {
  currentTab = tab;
  document.body.setAttribute('data-active-tab', tab);
  document.querySelectorAll('.nav-item').forEach((b) => b.classList.toggle('active', b.dataset.tab === tab));
  document.querySelectorAll('.view-pane').forEach((p) => p.classList.toggle('hidden', p.id !== `view-${tab}`));
  syncFolderHighlight();
  await refreshCurrentTab();
}

function syncFolderHighlight() {
  const onFiles = currentTab === 'files';
  $('view-root-btn').classList.toggle('active', onFiles && folderView === 'FILES');
  $('view-trash-btn').classList.toggle('active', onFiles && folderView === 'TRASH');
}

async function refreshAll() {
  await Promise.all([loadHeaderStats(), refreshCurrentTab()]);
}

async function refreshCurrentTab() {
  try {
    if (currentTab === 'files') {
      if (folderView === 'TRASH') await loadTrash();
      else await loadFiles(currentPath);
    } else if (currentTab === 'destinations') {
      await loadDestinations();
    } else if (currentTab === 'guard') {
      await loadGuard();
    } else if (currentTab === 'activity') {
      await loadActivity();
    }
  } catch (e) {
    showToast(e.message, 'error');
  }
}

async function loadHeaderStats() {
  try {
    const [dash, trash] = await Promise.all([api('/api/v1/dashboard'), api('/api/v1/trash')]);
    const st = dash.stats || {};
    webdavPrefix = dash.webdav_prefix || '/dav';
    $('nav-files-count').textContent = st.total_files || 0;
    $('count-all-files').textContent = st.total_files || 0;
    $('nav-backends-count').textContent = st.backends_online || 0;
    trashCache = trash.items || [];
    $('count-trash').textContent = trashCache.length;

    const hotB = st.local_hot_bytes || 0;
    const totalB = st.total_bytes || 0;
    const coldB = Math.max(0, totalB - hotB);
    $('pulse-hot').style.width = totalB > 0 ? `${Math.max(hotB > 0 ? 4 : 0, (hotB / totalB) * 100)}%` : '0%';
    $('pulse-cold').style.width = totalB > 0 ? `${Math.max(coldB > 0 ? 4 : 0, (coldB / totalB) * 100)}%` : '0%';
    $('legend-hot').textContent = fmtBytes(hotB);
    $('legend-total-bytes').textContent = fmtBytes(totalB);
    $('legend-total').textContent = st.total_files || 0;
    $('legend-cold-count').textContent = st.cold_files || 0;

    const cap = $('job-capsule-btn');
    const activeJobs = (st.jobs_pending || 0) + (st.jobs_running || 0);
    const failedJobs = st.jobs_failed || 0;
    if (failedJobs > 0) {
      cap.textContent = `${failedJobs} 个备份任务失败 · 点击处理`;
      cap.className = 'job-capsule has-error';
    } else if (activeJobs > 0) {
      cap.textContent = `后台正在同步 ${activeJobs} 个任务…`;
      cap.className = 'job-capsule';
    } else {
      cap.className = 'job-capsule hidden';
    }
  } catch { /* ignore */ }
}

// --- Files & Trash ---
async function loadFiles(p) {
  currentPath = p || '/';
  folderView = 'FILES';
  checkedIds.clear();
  syncFolderHighlight();
  const data = await api(`/api/v1/files?path=${encodeURIComponent(currentPath)}`);
  entriesCache = data.entries || [];
  renderFilesView();
}

async function loadTrash() {
  folderView = 'TRASH';
  checkedIds.clear();
  syncFolderHighlight();
  const data = await api('/api/v1/trash');
  trashCache = data.items || [];
  $('count-trash').textContent = trashCache.length;
  renderFilesView();
}

function renderBreadcrumbs() {
  if (folderView === 'TRASH') {
    $('crumb-bar').classList.add('hidden');
    return;
  }
  $('crumb-bar').classList.remove('hidden');
  const parts = currentPath.split('/').filter(Boolean);
  let acc = '';
  const crumbs = [`<button class="crumb ${parts.length === 0 ? 'current' : ''}" data-nav-dir="/" type="button">根目录</button>`];
  parts.forEach((part, idx) => {
    acc += '/' + part;
    const isLast = idx === parts.length - 1;
    crumbs.push(`<span class="muted">/</span><button class="crumb ${isLast ? 'current' : ''}" data-nav-dir="${esc(acc)}" type="button">${esc(part)}</button>`);
  });
  $('breadcrumbs').innerHTML = crumbs.join('');
}

function renderFilesView() {
  const isTrash = folderView === 'TRASH';
  $('files-heading').textContent = isTrash ? '回收站' : (currentPath === '/' ? '文件库' : currentPath);
  $('state-filter-pills').classList.toggle('hidden', isTrash);
  document.querySelectorAll('#state-filter-pills .pill').forEach((p) => {
    p.classList.toggle('active', p.dataset.stateFilter === stateFilter);
  });
  renderBreadcrumbs();

  const q = searchTerm.trim().toLowerCase();
  let rows = isTrash ? trashCache.slice() : entriesCache.slice();
  if (!isTrash && stateFilter !== 'ALL') {
    rows = rows.filter((e) => !e.is_dir && e.local_state === stateFilter);
  }
  if (q) {
    rows = rows.filter((e) => String(e.name || e.original_path || '').toLowerCase().includes(q));
  }

  const tbody = $('files-tbody');
  const tableEl = tbody.closest('table');
  const empty = $('files-empty');
  const toggleBtn = $('toggle-inspector-btn');

  if (rows.length === 0) {
    tbody.innerHTML = '';
    tableEl.classList.add('hidden');
    empty.classList.remove('hidden');
    toggleBtn.classList.add('hidden');
    $('empty-title').textContent = isTrash ? '回收站是空的' : (q || stateFilter !== 'ALL' ? '没有匹配的文件' : '当前目录为空');
    $('empty-desc').textContent = isTrash
      ? '软删除的文件会暂存这里，在清理前随时可以一键还原。'
      : '可直接拖拽本地文件到页面上传，或通过 WebDAV 客户端挂载写入。';
    $('empty-upload-btn').classList.toggle('hidden', isTrash);
    $('empty-webdav-btn').classList.toggle('hidden', isTrash);
    selectedNodeId = null;
    renderInspector();
    renderBulkBar(rows);
    return;
  }

  tableEl.classList.remove('hidden');
  empty.classList.add('hidden');

  const selectable = rows.filter((r) => isTrash || !r.is_dir);
  $('select-all-chk').checked = selectable.length > 0 && selectable.every((r) => checkedIds.has(r.id));

  if (isTrash) {
    toggleBtn.classList.add('hidden');
    selectedNodeId = null;
    tbody.innerHTML = rows.map((t) => `
      <tr data-trash-row="${esc(t.id)}">
        <td class="chk-col"><input type="checkbox" data-row-chk="${esc(t.id)}" ${checkedIds.has(t.id) ? 'checked' : ''} /></td>
        <td>
          <div class="file-cell">
            ${fileIconSvg(t.name, false)}
            <div>
              <div class="file-name">${esc(t.name)}</div>
              <div class="small muted mono">${esc(t.original_path)}</div>
            </div>
          </div>
        </td>
        <td><span class="status-label muted"><i class="dot muted-dot"></i>在回收站</span></td>
        <td class="num mono">${fmtBytes(t.size)}</td>
        <td><button class="btn btn-primary btn-sm" data-restore-trash="${esc(t.id)}" type="button">还原到目录</button></td>
        <td class="num mono muted">${fmtTime(t.deleted_at)}</td>
      </tr>
    `).join('');
    renderInspector();
    renderBulkBar(rows);
    return;
  }

  const fileRows = rows.filter((r) => !r.is_dir);
  toggleBtn.classList.toggle('hidden', fileRows.length === 0);
  if (selectedNodeId && !fileRows.some((r) => r.id === selectedNodeId)) {
    selectedNodeId = null;
  }

  tbody.innerHTML = rows.map((e) => {
    if (e.is_dir) {
      return `
        <tr data-open-dir="${esc(e.path)}">
          <td class="chk-col"></td>
          <td>
            <div class="file-cell">
              ${fileIconSvg(e.name, true)}
              <div class="file-name dir-name">${esc(e.name)}</div>
            </div>
          </td>
          <td><span class="muted small">目录</span></td>
          <td class="num muted">—</td>
          <td><span class="muted small">—</span></td>
          <td class="num mono muted">${fmtTime(e.mtime)}</td>
        </tr>`;
    }
    const isSel = e.id === selectedNodeId;
    const statusHtml = e.local_state === 'COLD'
      ? `<span class="status-label"><i class="dot cloud"></i>仅存云端</span>`
      : `<span class="status-label"><i class="dot ready"></i>本地就绪</span>`;
    const pinHtml = e.pinned
      ? `<span class="pin-mark" title="始终保留本地"><svg class="ico" style="width:13px;height:13px" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M12 17v5M9 10.76a2 2 0 0 1-1.11 1.79l-1.78.9A2 2 0 0 0 5 15.24V16a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1v-.76a2 2 0 0 0-1.11-1.79l-1.78-.9A2 2 0 0 1 15 10.76V7a1 1 0 0 1 1-1 2 2 0 0 0 0-4H8a2 2 0 0 0 0 4 1 1 0 0 1 1 1z"></path></svg></span>`
      : '';
    return `
      <tr class="${isSel ? 'selected' : ''}" data-select-file="${esc(e.id)}">
        <td class="chk-col"><input type="checkbox" data-row-chk="${esc(e.id)}" ${checkedIds.has(e.id) ? 'checked' : ''} /></td>
        <td>
          <div class="file-cell">
            ${fileIconSvg(e.name, false)}
            <div class="file-name">${esc(e.name)} ${pinHtml}</div>
          </div>
        </td>
        <td>${statusHtml}</td>
        <td class="num mono">${fmtBytes(e.size)}</td>
        <td><div class="replica-chips">${replicaChips(e.replicas)}</div></td>
        <td class="num mono muted">${fmtTime(e.mtime)}</td>
      </tr>`;
  }).join('');

  renderInspector();
  renderBulkBar(rows);
}

function renderBulkBar(rows) {
  const bar = $('bulk-bar');
  const selected = rows.filter((r) => checkedIds.has(r.id));
  if (selected.length === 0) { bar.classList.add('hidden'); return; }
  bar.classList.remove('hidden');
  $('bulk-count').textContent = `已选 ${selected.length} 项`;
  if (folderView === 'TRASH') {
    $('bulk-actions').innerHTML = `<button class="btn-bulk" data-bulk-act="restore" type="button">批量还原</button>`;
  } else {
    $('bulk-actions').innerHTML = `
      <button class="btn-bulk" data-bulk-act="evict" type="button">释放本地空间</button>
      <button class="btn-bulk" data-bulk-act="pin" type="button">设为保留本地</button>
      <button class="btn-bulk" data-bulk-act="delete" type="button">移入回收站</button>
    `;
  }
}

async function renderInspector() {
  const drawer = $('inspector-drawer');
  const body = $('inspector-body');
  const entry = entriesCache.find((e) => e.id === selectedNodeId && !e.is_dir);
  if (!inspectorOpen || !entry || folderView === 'TRASH') {
    drawer.classList.add('hidden');
    return;
  }
  drawer.classList.remove('hidden');
  body.innerHTML = `<div class="muted small">加载版本与校验详情...</div>`;
  try {
    const data = await api(`/api/v1/files/${entry.id}/versions`);
    const node = data.node;
    const versions = data.versions || [];
    const curVer = versions.find((v) => v.id === node.current_version_id) || versions[0];
    const modeLabel = curVer?.storage_mode === 'CHUNKED' ? '大文件分片加密' : '小文件打包加密（DVP1）';

    body.innerHTML = `
      <div>
        <h3 class="insp-title">${esc(node.name)}</h3>
        <div class="insp-path">${esc(node.path)}</div>
      </div>

      <div class="insp-section">
        <div class="insp-label">
          <span>数字指纹（SHA-256）</span>
          <button class="text-link" type="button" data-copy-hash="${esc(curVer?.sha256 || '')}">复制</button>
        </div>
        <div class="hash-box">${esc(curVer?.sha256 || '待计算')}</div>
        <div class="kv-row"><span class="muted">加密封装</span><span>AES-256-GCM · ${modeLabel}</span></div>
        <div class="kv-row"><span class="muted">本地状态</span><span>${entry.local_state === 'COLD' ? '仅存云端（访问自动回源）' : '本地就绪'}</span></div>
      </div>

      <div class="insp-actions">
        <a class="btn btn-primary btn-full" href="/api/v1/files/${esc(node.id)}/download?token=${encodeURIComponent(token)}">下载文件</a>
        ${entry.local_state === 'HOT'
          ? `<button class="btn btn-secondary btn-full" data-insp-act="evict" data-id="${esc(node.id)}" type="button">释放本地空间</button>`
          : `<button class="btn btn-secondary btn-full" data-insp-act="restore-cur" data-id="${esc(node.id)}" data-vid="${esc(curVer?.id || '')}" type="button">取回到本地</button>`}
        <button class="btn btn-secondary btn-full" data-insp-act="pin" data-id="${esc(node.id)}" data-pin="${!entry.pinned}" type="button">${entry.pinned ? '取消「始终保留本地」' : '设为始终保留本地'}</button>
        <button class="btn btn-danger-ghost btn-full" data-insp-act="delete" data-id="${esc(node.id)}" type="button">移入回收站</button>
      </div>

      <div class="insp-section">
        <div class="insp-label">
          <span>历史版本与恢复</span>
          <span class="mono">${versions.length} 个版本</span>
        </div>
        <div class="field">
          <span>恢复模式</span>
          <select id="insp-restore-mode">
            <option value="overwrite">覆盖原路径</option>
            <option value="rename">另存为副本（不覆盖）</option>
            <option value="target_path">指定新路径</option>
          </select>
          <input id="insp-restore-target" type="text" class="hidden" placeholder="/restored/file.ext" />
        </div>
        ${versions.map((v) => `
          <div class="ver-item">
            <div class="ver-item-top">
              <strong>v${v.version_no}${v.id === node.current_version_id ? '（当前）' : ''}</strong>
              <span class="mono muted">${fmtBytes(v.size)} · ${v.local_state === 'COLD' ? '仅云端' : '本地'}</span>
            </div>
            <div class="replica-chips">${replicaChips(v.replicas)}</div>
            <div class="ver-item-top">
              <span class="muted">${fmtTime(v.created_at)}</span>
              <div class="ver-item-actions">
                <a class="btn btn-secondary btn-sm" href="/api/v1/files/${esc(node.id)}/download?version_id=${esc(v.id)}&token=${encodeURIComponent(token)}">下载</a>
                <button class="btn btn-primary btn-sm" data-restore-ver="${esc(v.id)}" data-node-id="${esc(node.id)}" type="button">恢复</button>
              </div>
            </div>
          </div>
        `).join('')}
      </div>
    `;
  } catch (e) {
    body.innerHTML = `<div class="alert-err">${esc(e.message)}</div>`;
  }
}

// --- Destinations & Rules ---
async function loadDestinations() {
  const [beRes, rRes] = await Promise.all([api('/api/v1/backends'), api('/api/v1/rules')]);
  backendsCache = beRes.backends || [];
  rulesCache = rRes.rules || [];
  const nameMap = Object.fromEntries(backendsCache.map((b) => [b.id, b.name]));

  const bList = $('backends-list');
  if (backendsCache.length === 0) {
    bList.innerHTML = `
      <div class="empty-state compact">
        <div class="empty-title">尚未配置云端备份目的地</div>
        <p class="empty-desc">支持 Telegram、OneDrive、Google Drive、S3、外部 WebDAV 与本地异盘，添加后自动多云加密同步。</p>
        <button class="btn btn-primary btn-sm" id="inline-add-backend-btn" type="button">+ 添加第一个云端</button>
      </div>`;
  } else {
    bList.innerHTML = backendsCache.map((b) => {
      const dotCls = !b.enabled ? 'muted-dot' : (b.status === 'HEALTHY' ? 'ready' : (b.status === 'ERROR' ? 'danger-dot' : 'cloud'));
      const statusTxt = !b.enabled ? '已停用' : (b.status === 'HEALTHY' ? '正常' : (b.status === 'ERROR' ? '异常' : '未检测'));
      return `
        <div class="list-row">
          <div class="row-copy">
            <div class="row-title">
              <i class="dot ${dotCls}"></i>
              <span>${esc(b.name)}</span>
              <span class="chip">${esc(driverLabels[b.driver_type] || b.driver_type)}</span>
              <span class="chip">${b.layout === 'MIRROR' ? '原样镜像' : '加密打包'}</span>
              <span class="small muted">${statusTxt}</span>
            </div>
            <div class="row-desc">
              回源优先级 <span class="mono">${b.priority}</span>
              ${b.last_check_at ? ` · 最近检测 <span class="mono">${fmtTime(b.last_check_at)}</span>` : ''}
              ${b.last_error ? ` · <span style="color:var(--signal-danger)">${esc(b.last_error)}</span>` : ''}
            </div>
          </div>
          <div class="row-actions">
            <button class="btn btn-secondary btn-sm" data-bact="test" data-id="${esc(b.id)}" type="button">测试连通</button>
            <button class="btn btn-secondary btn-sm" data-bact="edit" data-id="${esc(b.id)}" type="button">编辑</button>
            <button class="btn btn-danger-ghost btn-sm" data-bact="delete" data-id="${esc(b.id)}" type="button">删除</button>
          </div>
        </div>`;
    }).join('');
  }

  const rList = $('rules-list');
  if (rulesCache.length === 0) {
    rList.innerHTML = `
      <div class="empty-state compact">
        <div class="empty-title">当前使用默认全量备份</div>
        <p class="empty-desc">所有文件默认备份到全部已启用的云端；如需按目录或后缀分流，点击右上角「新建分流策略」。</p>
      </div>`;
  } else {
    rList.innerHTML = rulesCache.map((r) => {
      const sizeDesc = (r.min_size || r.max_size) ? `（${fmtBytes(r.min_size)} ~ ${r.max_size > 0 ? fmtBytes(r.max_size) : '∞'}）` : '';
      const chips = (r.backend_ids || []).map((id) => `<span class="chip">${esc(nameMap[id] || id)}</span>`).join(' ');
      return `
        <div class="list-row">
          <div class="row-copy">
            <div class="row-title">
              <i class="dot ${r.enabled ? 'ready' : 'muted-dot'}"></i>
              <span>${esc(r.name)}</span>
              <span class="small muted mono">#${r.priority}</span>
            </div>
            <div class="row-desc">匹配 <code>${esc(r.path_pattern)}</code>${sizeDesc} → ${chips || '无'} · ${r.stop_on_match ? '命中后停止' : '继续叠加'}</div>
          </div>
          <div class="row-actions">
            <button class="btn btn-secondary btn-sm" data-ract="edit" data-id="${esc(r.id)}" type="button">编辑</button>
            <button class="btn btn-danger-ghost btn-sm" data-ract="delete" data-id="${esc(r.id)}" type="button">删除</button>
          </div>
        </div>`;
    }).join('');
  }
}

function syncDriverFields() {
  const drv = $('be-driver').value;
  ['s3', 'webdav', 'localfs', 'telegram', 'onedrive', 'gdrive'].forEach((k) => {
    const el = $(`be-fields-${k}`);
    if (el) el.classList.toggle('hidden', drv !== k);
  });
  $('be-tg-mtproto-opts').classList.toggle('hidden', $('be-tg-mode').value !== 'mtproto');
}

function openAddBackendModal() {
  $('backend-modal-title').textContent = '添加云端备份目的地';
  $('backend-form').reset();
  $('be-id').value = '';
  $('be-driver').disabled = false;
  $('be-driver').value = 'telegram';
  $('be-priority').value = '100';
  $('be-enabled').checked = true;
  $('be-s3-region').value = 'us-east-1';
  $('be-s3-prefix').value = 'davault';
  $('be-dav-prefix').value = 'davault';
  $('be-od-tenant').value = 'common';
  $('be-od-prefix').value = 'davault';
  $('be-gd-root').value = 'root';
  $('be-gd-prefix').value = 'davault';
  $('be-s3-pathstyle').checked = true;
  $('be-tg-mode').value = 'mtproto';
  $('be-error').classList.add('hidden');
  syncDriverFields();
  $('backend-modal').classList.remove('hidden');
}

function openEditBackendModal(id) {
  const b = backendsCache.find((x) => x.id === id);
  if (!b) return;
  $('backend-modal-title').textContent = `编辑目的地：${b.name}`;
  $('be-id').value = b.id;
  $('be-name').value = b.name;
  $('be-driver').value = b.driver_type;
  $('be-driver').disabled = true;
  $('be-layout').value = b.layout;
  $('be-priority').value = b.priority;
  $('be-enabled').checked = b.enabled;
  const cfg = b.config || {};
  $('be-local-root').value = cfg.root_dir || '';
  $('be-dav-url').value = cfg.url || '';
  $('be-dav-user').value = cfg.username || '';
  $('be-dav-pass').value = cfg.password || '';
  $('be-dav-prefix').value = cfg.prefix || 'davault';
  $('be-s3-endpoint').value = cfg.endpoint || '';
  $('be-s3-bucket').value = cfg.bucket || '';
  $('be-s3-region').value = cfg.region || 'us-east-1';
  $('be-s3-ak').value = cfg.access_key_id || '';
  $('be-s3-sk').value = cfg.secret_access_key || '';
  $('be-s3-prefix').value = cfg.prefix || 'davault';
  $('be-s3-pathstyle').checked = cfg.force_path_style !== false;
  $('be-tg-mode').value = cfg.mode || 'mtproto';
  $('be-tg-channel').value = cfg.channel_id ?? '';
  $('be-tg-api-id').value = cfg.api_id || '';
  $('be-tg-api-hash').value = cfg.api_hash || '';
  $('be-tg-access-hash').value = cfg.channel_access_hash || '';
  $('be-tg-max-chunk').value = cfg.max_chunk_size || 0;
  $('be-tg-tokens').value = Array.isArray(cfg.bot_tokens) ? cfg.bot_tokens.join('\n') : '';
  $('be-od-client-id').value = cfg.client_id || '';
  $('be-od-client-secret').value = cfg.client_secret || '';
  $('be-od-tenant').value = cfg.tenant_id || 'common';
  $('be-od-prefix').value = cfg.prefix || 'davault';
  $('be-od-refresh').value = cfg.refresh_token || '';
  $('be-gd-client-id').value = cfg.client_id || '';
  $('be-gd-client-secret').value = cfg.client_secret || '';
  $('be-gd-root').value = cfg.root_folder_id || 'root';
  $('be-gd-prefix').value = cfg.prefix || 'davault';
  $('be-gd-refresh').value = cfg.refresh_token || '';
  $('be-gd-sa').value = cfg.service_account_json || '';
  $('be-error').classList.add('hidden');
  syncDriverFields();
  $('backend-modal').classList.remove('hidden');
}

function renderRuleBackendCheckboxes(selectedIds) {
  const sel = new Set(selectedIds || []);
  const box = $('rl-backends-box');
  if (backendsCache.length === 0) {
    box.innerHTML = `<span class="muted small">请先添加至少一个备份目的地</span>`;
    return;
  }
  box.innerHTML = backendsCache.map((b) => `
    <label class="checkbox-inline">
      <input type="checkbox" class="rl-be-chk" value="${esc(b.id)}" ${sel.has(b.id) ? 'checked' : ''} />
      <span>${esc(b.name)}（${esc(driverLabels[b.driver_type] || b.driver_type)}）</span>
    </label>
  `).join('');
}

// --- Guard (Ops + Manifest + Alerts) ---
async function loadGuard() {
  const [ops, manifest, alerts] = await Promise.all([
    api('/api/v1/ops/status'),
    api('/api/v1/manifest/status'),
    api('/api/v1/settings/alerts'),
  ]);

  $('manifest-status-line').textContent = manifest.last_backup_at
    ? `最近灾难恢复快照（DVM1）：${fmtTime(manifest.last_backup_at)} · 已上传 ${manifest.backend_count} 个云端${manifest.last_error ? `（最近错误：${manifest.last_error}）` : ''}`
    : '尚未生成灾难恢复快照（DVM1）：生成后会加密同步到全部云端，Telegram 频道会自动置顶。';

  const d = ops.disk || {};
  const p = ops.policy || {};
  const pct = d.available ? d.used_pct.toFixed(1) : '0.0';
  const segCls = d.used_pct >= (p.disk_high_watermark_pct || 80) ? 'danger' : (d.used_pct >= (p.disk_low_watermark_pct || 60) ? 'cold' : 'hot');
  $('ops-disk-box').innerHTML = d.available ? `
    <div style="display:flex;justify-content:space-between;margin-bottom:6px;flex-wrap:wrap;gap:6px">
      <span>本地存储挂载点：<code>${esc(d.path)}</code></span>
      <span class="mono">已用 <strong>${fmtBytes(d.used_bytes)}</strong> / ${fmtBytes(d.total_bytes)}（<strong>${pct}%</strong>）</span>
    </div>
    <div class="pulse-track" style="width:100%;height:7px"><div class="pulse-seg ${segCls}" style="width:${Math.min(100, d.used_pct)}%"></div></div>
  ` : '无法读取文件系统容量信息';

  const m = ops.metrics || {};
  $('ops-metrics-grid').innerHTML = `
    <div class="metric-cell"><div class="metric-label">透明回源 / 失败</div><div class="metric-val">${m.recalls_total || 0} / ${m.recall_errors_total || 0}</div></div>
    <div class="metric-cell"><div class="metric-label">冷淘汰 / 释放</div><div class="metric-val">${m.auto_evictions_total || 0} · ${fmtBytes(m.auto_evicted_bytes_total || 0)}</div></div>
    <div class="metric-cell"><div class="metric-label">GC 重打包 / 清理</div><div class="metric-val">${m.gc_compacted_packs_total || 0} / ${m.gc_deleted_objects_total || 0}</div></div>
    <div class="metric-cell"><div class="metric-label">巡检 / 损坏 / 自愈</div><div class="metric-val">${m.verify_checked_total || 0} / ${m.verify_corrupt_total || 0} / ${m.verify_healed_total || 0}</div></div>
  `;

  const runs = [];
  if (ops.last_evict) runs.push(`最近淘汰（${fmtTime(ops.last_evict.ran_at)}）：释放 ${ops.last_evict.evicted_files} 个（${fmtBytes(ops.last_evict.evicted_bytes)}）`);
  if (ops.last_gc) runs.push(`最近 GC（${fmtTime(ops.last_gc.ran_at)}）：清理版本 ${ops.last_gc.purged_versions}，重打包 ${ops.last_gc.compacted_packs}，回收 ${fmtBytes(ops.last_gc.reclaimed_bytes)}`);
  if (ops.last_verify) runs.push(`最近巡检（${fmtTime(ops.last_verify.ran_at)}）：检查 ${ops.last_verify.checked}，损坏 ${ops.last_verify.corrupted}，自愈 ${ops.last_verify.healed}`);
  $('ops-last-runs').textContent = runs.length ? runs.join(' ｜ ') : '尚未执行过手动或定时维护任务。';

  $('op-auto-evict').checked = !!p.auto_evict_enabled;
  $('op-max-mb').value = p.max_local_bytes ? Math.round(p.max_local_bytes / (1024 * 1024)) : 0;
  $('op-high-pct').value = p.disk_high_watermark_pct || 80;
  $('op-low-pct').value = p.disk_low_watermark_pct || 60;
  $('op-min-age-hr').value = Math.round((p.evict_min_age_sec || 0) / 3600);
  $('op-trash-days').value = p.trash_retention_days ?? 30;
  $('op-keep-vers').value = p.keep_last_versions || 5;
  $('op-dead-ratio').value = p.compact_dead_ratio || 0.5;
  $('op-gc-enabled').checked = !!p.gc_enabled;
  $('op-verify-enabled').checked = !!p.verify_enabled;
  $('op-verify-full').checked = !!p.verify_full_decrypt;
  $('op-verify-heal').checked = !!p.verify_auto_heal;

  $('al-enabled').checked = !!alerts.enabled;
  $('al-webhook').value = alerts.webhook_url || '';
  $('al-tg-token').value = alerts.telegram_bot_token || '';
  $('al-tg-chat').value = alerts.telegram_chat_id || '';
}

// --- Activity & Jobs ---
async function loadActivity() {
  document.querySelectorAll('#activity-mode-pills .pill').forEach((p) => {
    p.classList.toggle('active', p.dataset.actMode === activityMode);
  });
  $('jobs-filter').classList.toggle('hidden', activityMode !== 'jobs');

  const list = $('activity-list');
  if (activityMode === 'audit') {
    const data = await api('/api/v1/audit?limit=100');
    const logs = data.logs || [];
    if (logs.length === 0) {
      list.innerHTML = `<div class="empty-state compact"><div class="empty-title">暂无操作记录</div><p class="empty-desc">文件上传、冷热切换、巡检自愈与配置变更都会记录在这里。</p></div>`;
      return;
    }
    list.innerHTML = logs.map((l) => `
      <div class="timeline-row">
        <div class="timeline-main">
          <div class="row-title">
            <span>${esc(actionTitles[l.action] || l.action)}</span>
            ${l.target_path ? `<span class="chip">${esc(l.target_path)}</span>` : ''}
            <span class="small muted">${esc(l.actor)}</span>
          </div>
          ${l.detail ? `<div class="row-desc">${esc(l.detail)}</div>` : ''}
        </div>
        <div class="timeline-time">${fmtTime(l.created_at)}</div>
      </div>
    `).join('');
  } else {
    const state = $('jobs-filter').value;
    const data = await api(`/api/v1/jobs?state=${encodeURIComponent(state)}&limit=100`);
    const jobs = data.jobs || [];
    if (jobs.length === 0) {
      list.innerHTML = `<div class="empty-state compact"><div class="empty-title">暂无后台同步任务</div><p class="empty-desc">写入文件后，打包与多云上传任务会自动进入持久化队列执行。</p></div>`;
      return;
    }
    list.innerHTML = jobs.map((j) => {
      const cls = j.state === 'DONE' ? 'ok' : (j.state === 'FAILED' ? 'err' : 'warn');
      return `
        <div class="timeline-row">
          <div class="timeline-main">
            <div class="row-title">
              <span class="chip ${cls}">${esc(j.state)}</span>
              <span class="mono">${esc(j.job_type)}</span>
              <span class="small muted">重试 ${j.retries}/${j.max_retries}</span>
            </div>
            <div class="row-desc mono">${esc(j.dedupe_key)}</div>
            ${j.last_error ? `<div class="row-desc" style="color:var(--signal-danger)">${esc(j.last_error)}</div>` : ''}
          </div>
          <div class="row-actions">
            <span class="timeline-time">${fmtTime(j.updated_at)}</span>
            ${j.state === 'FAILED' ? `<button class="btn btn-primary btn-sm" data-retry-job="${esc(j.id)}" type="button">重试</button>` : ''}
          </div>
        </div>`;
    }).join('');
  }
}

// --- Event Listeners ---
document.querySelectorAll('.theme-toggle-trigger').forEach((btn) => {
  btn.addEventListener('click', () => {
    const isDark = document.documentElement.getAttribute('data-theme') === 'dark';
    applyTheme(isDark ? 'light' : 'dark');
  });
});

$('login-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  $('login-error').classList.add('hidden');
  try {
    const res = await api('/api/v1/auth/login', {
      method: 'POST',
      body: { username: $('login-username').value.trim(), password: $('login-password').value },
    });
    token = res.token;
    localStorage.setItem('davault_token', token);
    showApp(res.user);
    await refreshAll();
  } catch (err) {
    $('login-error').textContent = err.message;
    $('login-error').classList.remove('hidden');
  }
});

$('logout-btn').addEventListener('click', logout);

document.querySelectorAll('.nav-item').forEach((btn) => {
  btn.addEventListener('click', () => switchTab(btn.dataset.tab));
});

$('view-root-btn').addEventListener('click', async () => {
  folderView = 'FILES';
  if (currentTab !== 'files') await switchTab('files');
  else await loadFiles('/');
});
$('view-trash-btn').addEventListener('click', async () => {
  folderView = 'TRASH';
  if (currentTab !== 'files') await switchTab('files');
  else await loadTrash();
});
$('job-capsule-btn').addEventListener('click', async () => {
  activityMode = 'jobs';
  await switchTab('activity');
});

document.querySelectorAll('[data-close]').forEach((el) => {
  el.addEventListener('click', () => $(el.dataset.close).classList.add('hidden'));
});

$('state-filter-pills').addEventListener('click', (e) => {
  const btn = e.target.closest('[data-state-filter]');
  if (!btn) return;
  stateFilter = btn.dataset.stateFilter;
  checkedIds.clear();
  renderFilesView();
});

$('file-search-input').addEventListener('input', (e) => {
  searchTerm = e.target.value;
  renderFilesView();
});

document.addEventListener('keydown', (e) => {
  if (e.key === '/' && document.activeElement?.tagName !== 'INPUT' && document.activeElement?.tagName !== 'TEXTAREA') {
    e.preventDefault();
    if (currentTab !== 'files') switchTab('files');
    $('file-search-input').focus();
  }
  if (e.key === 'Escape') {
    document.querySelectorAll('.modal').forEach((m) => m.classList.add('hidden'));
  }
});

$('breadcrumbs').addEventListener('click', (e) => {
  const btn = e.target.closest('[data-nav-dir]');
  if (btn) loadFiles(btn.dataset.navDir);
});

$('refresh-files-btn').addEventListener('click', refreshAll);

$('mkdir-btn').addEventListener('click', async () => {
  const name = prompt('输入新文件夹名称：');
  if (!name || !name.trim()) return;
  const fullPath = currentPath === '/' ? `/${name.trim()}` : `${currentPath}/${name.trim()}`;
  try {
    await api('/api/v1/files/mkdir', { method: 'POST', body: { path: fullPath } });
    showToast(`已创建目录 ${fullPath}`);
    await loadFiles(currentPath);
  } catch (e) {
    showToast(e.message, 'error');
  }
});

$('flush-btn').addEventListener('click', async () => {
  try {
    const res = await api('/api/v1/backup/flush', { method: 'POST' });
    showToast(`打包备份完成，处理 ${res.processed_jobs} 个任务`);
    await refreshAll();
  } catch (e) {
    showToast(e.message, 'error');
  }
});

$('toggle-inspector-btn').addEventListener('click', () => { inspectorOpen = !inspectorOpen; renderInspector(); });
$('close-inspector-btn').addEventListener('click', () => { inspectorOpen = false; renderInspector(); });

$('select-all-chk').addEventListener('change', (e) => {
  const rows = folderView === 'TRASH' ? trashCache : entriesCache.filter((x) => !x.is_dir);
  if (e.target.checked) rows.forEach((r) => checkedIds.add(r.id));
  else checkedIds.clear();
  renderFilesView();
});

$('files-tbody').addEventListener('click', async (e) => {
  const restoreTrashBtn = e.target.closest('[data-restore-trash]');
  if (restoreTrashBtn) {
    try {
      const res = await api(`/api/v1/trash/${restoreTrashBtn.dataset.restoreTrash}/restore`, { method: 'POST' });
      showToast(`已还原至 ${res.node.path}`);
      await refreshAll();
    } catch (err) { showToast(err.message, 'error'); }
    return;
  }
  const chk = e.target.closest('[data-row-chk]');
  if (chk) {
    if (chk.checked) checkedIds.add(chk.dataset.rowChk);
    else checkedIds.delete(chk.dataset.rowChk);
    renderFilesView();
    return;
  }
  const dirRow = e.target.closest('[data-open-dir]');
  if (dirRow) { loadFiles(dirRow.dataset.openDir); return; }
  const fileRow = e.target.closest('[data-select-file]');
  if (fileRow) {
    selectedNodeId = fileRow.dataset.selectFile;
    inspectorOpen = true;
    renderFilesView();
  }
});

$('bulk-clear-btn').addEventListener('click', () => { checkedIds.clear(); renderFilesView(); });
$('bulk-actions').addEventListener('click', async (e) => {
  const btn = e.target.closest('[data-bulk-act]');
  if (!btn) return;
  const act = btn.dataset.bulkAct;
  const ids = Array.from(checkedIds);
  let ok = 0; let fail = 0;
  for (const id of ids) {
    try {
      if (act === 'evict') await api(`/api/v1/files/${id}/evict`, { method: 'POST' });
      else if (act === 'pin') await api(`/api/v1/files/${id}/pin`, { method: 'POST', body: { pinned: true } });
      else if (act === 'delete') await api(`/api/v1/files/${id}`, { method: 'DELETE' });
      else if (act === 'restore') await api(`/api/v1/trash/${id}/restore`, { method: 'POST' });
      ok += 1;
    } catch { fail += 1; }
  }
  checkedIds.clear();
  showToast(`批量完成：成功 ${ok} 项${fail ? `，跳过/失败 ${fail} 项` : ''}`);
  await refreshAll();
});

$('inspector-body').addEventListener('change', (e) => {
  if (e.target.id === 'insp-restore-mode') {
    $('insp-restore-target').classList.toggle('hidden', e.target.value !== 'target_path');
  }
});

$('inspector-body').addEventListener('click', async (e) => {
  const copyBtn = e.target.closest('[data-copy-hash]');
  if (copyBtn) {
    try { await navigator.clipboard.writeText(copyBtn.dataset.copyHash); showToast('已复制 SHA-256 指纹'); }
    catch { showToast('复制失败', 'error'); }
    return;
  }
  const restoreBtn = e.target.closest('[data-restore-ver]');
  if (restoreBtn) {
    try {
      const mode = $('insp-restore-mode').value;
      const target_path = $('insp-restore-target').value.trim();
      const res = await api(`/api/v1/files/${restoreBtn.dataset.nodeId}/restore`, {
        method: 'POST',
        body: { version_id: restoreBtn.dataset.restoreVer, mode, target_path },
      });
      showToast(`已从云端恢复到 ${res.node.path}`);
      await refreshAll();
    } catch (err) { showToast(err.message, 'error'); }
    return;
  }
  const actBtn = e.target.closest('[data-insp-act]');
  if (!actBtn) return;
  const act = actBtn.dataset.inspAct;
  const id = actBtn.dataset.id;
  try {
    if (act === 'evict') {
      await api(`/api/v1/files/${id}/evict`, { method: 'POST' });
      showToast('已安全释放本地空间，状态转为仅存云端');
    } else if (act === 'restore-cur') {
      await api(`/api/v1/files/${id}/restore`, { method: 'POST', body: { version_id: actBtn.dataset.vid, mode: 'overwrite' } });
      showToast('已从云端取回到本地');
    } else if (act === 'pin') {
      const pinned = actBtn.dataset.pin === 'true';
      await api(`/api/v1/files/${id}/pin`, { method: 'POST', body: { pinned } });
      showToast(pinned ? '已设为始终保留本地' : '已取消本地保留');
    } else if (act === 'delete') {
      if (!confirm('确认将此文件移入回收站？')) return;
      await api(`/api/v1/files/${id}`, { method: 'DELETE' });
      selectedNodeId = null;
      showToast('已移入回收站');
    }
    await refreshAll();
  } catch (err) { showToast(err.message, 'error'); }
});

// Upload modal + drag-and-drop
let pendingUploadFile = null;
function openUploadModal(file = null) {
  pendingUploadFile = file;
  $('upload-form').reset();
  if (file) {
    $('dropzone-label').textContent = `已选择：${file.name}（${fmtBytes(file.size)}）`;
    $('up-path').value = currentPath === '/' ? `/${file.name}` : `${currentPath}/${file.name}`;
  } else {
    $('dropzone-label').textContent = '点击选择本地文件，或拖拽到此处';
    $('up-path').value = currentPath === '/' ? '/note.txt' : `${currentPath}/note.txt`;
  }
  $('upload-modal').classList.remove('hidden');
}

$('upload-file-btn').addEventListener('click', () => openUploadModal());
$('empty-upload-btn').addEventListener('click', () => openUploadModal());
const dz = $('modal-dropzone');
dz.addEventListener('click', () => $('up-file-input').click());
dz.addEventListener('dragover', (e) => { e.preventDefault(); dz.classList.add('dragover'); });
dz.addEventListener('dragleave', () => dz.classList.remove('dragover'));
dz.addEventListener('drop', (e) => {
  e.preventDefault(); dz.classList.remove('dragover');
  const f = e.dataTransfer?.files?.[0];
  if (f) openUploadModal(f);
});
$('up-file-input').addEventListener('change', (e) => {
  const f = e.target.files?.[0];
  if (f) {
    pendingUploadFile = f;
    $('dropzone-label').textContent = `已选择：${f.name}（${fmtBytes(f.size)}）`;
    $('up-path').value = currentPath === '/' ? `/${f.name}` : `${currentPath}/${f.name}`;
  }
});

const dropHost = $('files-drop-host');
let dragDepth = 0;
dropHost.addEventListener('dragenter', (e) => {
  if (!e.dataTransfer?.types?.includes('Files')) return;
  e.preventDefault(); dragDepth += 1; $('drag-overlay').classList.remove('hidden');
});
dropHost.addEventListener('dragover', (e) => { if (e.dataTransfer?.types?.includes('Files')) e.preventDefault(); });
dropHost.addEventListener('dragleave', () => { dragDepth = Math.max(0, dragDepth - 1); if (dragDepth === 0) $('drag-overlay').classList.add('hidden'); });
dropHost.addEventListener('drop', (e) => {
  e.preventDefault(); dragDepth = 0; $('drag-overlay').classList.add('hidden');
  const f = e.dataTransfer?.files?.[0];
  if (f) openUploadModal(f);
});

$('upload-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  if (!pendingUploadFile) { showToast('请先选择要上传的本地文件', 'error'); return; }
  const targetPath = $('up-path').value.trim();
  try {
    await api(`/api/v1/files/upload?path=${encodeURIComponent(targetPath)}`, { method: 'POST', body: pendingUploadFile });
    $('upload-modal').classList.add('hidden');
    pendingUploadFile = null;
    showToast(`已上传 ${targetPath}`);
    await refreshAll();
  } catch (err) { showToast(err.message, 'error'); }
});

// WebDAV guide
function openWebDAVModal() {
  $('webdav-endpoint-code').textContent = `${location.origin}${webdavPrefix}/`;
  $('webdav-modal').classList.remove('hidden');
}
$('webdav-guide-btn').addEventListener('click', openWebDAVModal);
$('empty-webdav-btn').addEventListener('click', openWebDAVModal);
$('copy-dav-btn').addEventListener('click', async () => {
  try { await navigator.clipboard.writeText($('webdav-endpoint-code').textContent); showToast('已复制 WebDAV 地址'); }
  catch { showToast('复制失败', 'error'); }
});

// Backends & OAuth2
$('add-backend-btn').addEventListener('click', openAddBackendModal);
$('be-driver').addEventListener('change', syncDriverFields);
$('be-tg-mode').addEventListener('change', syncDriverFields);

$('backends-list').addEventListener('click', async (e) => {
  if (e.target.closest('#inline-add-backend-btn')) { openAddBackendModal(); return; }
  const btn = e.target.closest('[data-bact]');
  if (!btn) return;
  const { bact, id } = btn.dataset;
  const b = backendsCache.find((x) => x.id === id);
  if (!b) return;
  if (bact === 'edit') { openEditBackendModal(id); return; }
  if (bact === 'test') {
    try {
      const res = await api(`/api/v1/backends/${id}/test`, { method: 'POST' });
      if (res.ok) showToast(`${b.name} 真实写入与 Range 探测通过`);
      else showToast(`探测失败：${res.error}`, 'error');
      await loadDestinations();
    } catch (err) { showToast(err.message, 'error'); }
  } else if (bact === 'delete') {
    if (!confirm(`确认删除目的地「${b.name}」？（不会删除远端已有文件）`)) return;
    try {
      await api(`/api/v1/backends/${id}`, { method: 'DELETE' });
      showToast('已删除目的地');
      await refreshAll();
    } catch (err) { showToast(err.message, 'error'); }
  }
});

async function genOAuthURL(provider) {
  try {
    const body = provider === 'onedrive'
      ? { client_id: $('be-od-client-id').value.trim(), tenant_id: $('be-od-tenant').value.trim(), redirect_uri: $('be-od-redirect').value.trim() }
      : { client_id: $('be-gd-client-id').value.trim(), redirect_uri: $('be-gd-redirect').value.trim() };
    const res = await api(`/api/v1/oauth/${provider}/url`, { method: 'POST', body });
    prompt('请复制以下链接到浏览器完成授权，然后粘贴回调参数中的 code：', res.url);
  } catch (e) { showToast(e.message, 'error'); }
}

async function exchangeOAuthCode(provider) {
  try {
    if (provider === 'onedrive') {
      const res = await api('/api/v1/oauth/onedrive/exchange', {
        method: 'POST',
        body: {
          client_id: $('be-od-client-id').value.trim(),
          client_secret: $('be-od-client-secret').value,
          tenant_id: $('be-od-tenant').value.trim(),
          redirect_uri: $('be-od-redirect').value.trim(),
          code: $('be-od-code').value.trim(),
        },
      });
      $('be-od-refresh').value = res.refresh_token;
      showToast('OneDrive Refresh Token 获取成功');
    } else {
      const res = await api('/api/v1/oauth/gdrive/exchange', {
        method: 'POST',
        body: {
          client_id: $('be-gd-client-id').value.trim(),
          client_secret: $('be-gd-client-secret').value,
          redirect_uri: $('be-gd-redirect').value.trim(),
          code: $('be-gd-code').value.trim(),
        },
      });
      $('be-gd-refresh').value = res.refresh_token;
      showToast('Google Drive Refresh Token 获取成功');
    }
  } catch (e) { showToast(e.message, 'error'); }
}

$('od-gen-url-btn').addEventListener('click', () => genOAuthURL('onedrive'));
$('od-exchange-btn').addEventListener('click', () => exchangeOAuthCode('onedrive'));
$('gd-gen-url-btn').addEventListener('click', () => genOAuthURL('gdrive'));
$('gd-exchange-btn').addEventListener('click', () => exchangeOAuthCode('gdrive'));

$('backend-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  $('be-error').classList.add('hidden');
  const id = $('be-id').value;
  const driver = $('be-driver').value;
  let config = {};
  if (driver === 'localfs') config = { root_dir: $('be-local-root').value.trim() };
  else if (driver === 'webdav') config = { url: $('be-dav-url').value.trim(), username: $('be-dav-user').value.trim(), password: $('be-dav-pass').value, prefix: $('be-dav-prefix').value.trim() };
  else if (driver === 's3') config = { endpoint: $('be-s3-endpoint').value.trim(), bucket: $('be-s3-bucket').value.trim(), region: $('be-s3-region').value.trim(), access_key_id: $('be-s3-ak').value.trim(), secret_access_key: $('be-s3-sk').value, prefix: $('be-s3-prefix').value.trim(), force_path_style: $('be-s3-pathstyle').checked };
  else if (driver === 'telegram') config = { mode: $('be-tg-mode').value, api_id: Number($('be-tg-api-id').value) || 0, api_hash: $('be-tg-api-hash').value.trim(), bot_tokens: $('be-tg-tokens').value.split(/\r?\n/).map((s) => s.trim()).filter(Boolean), channel_id: Number($('be-tg-channel').value.trim()) || 0, channel_access_hash: Number($('be-tg-access-hash').value.trim()) || 0, max_chunk_size: Number($('be-tg-max-chunk').value) || 0 };
  else if (driver === 'onedrive') config = { client_id: $('be-od-client-id').value.trim(), client_secret: $('be-od-client-secret').value, tenant_id: $('be-od-tenant').value.trim() || 'common', refresh_token: $('be-od-refresh').value.trim(), prefix: $('be-od-prefix').value.trim() };
  else if (driver === 'gdrive') config = { client_id: $('be-gd-client-id').value.trim(), client_secret: $('be-gd-client-secret').value, refresh_token: $('be-gd-refresh').value.trim(), service_account_json: $('be-gd-sa').value.trim(), root_folder_id: $('be-gd-root').value.trim() || 'root', prefix: $('be-gd-prefix').value.trim() };

  const body = { name: $('be-name').value.trim(), driver_type: driver, layout: $('be-layout').value, priority: Number($('be-priority').value) || 100, enabled: $('be-enabled').checked, config };
  try {
    if (id) { await api(`/api/v1/backends/${id}`, { method: 'PUT', body }); showToast('目的地配置已更新'); }
    else { await api('/api/v1/backends', { method: 'POST', body }); showToast('目的地已添加'); }
    $('backend-modal').classList.add('hidden');
    await refreshAll();
  } catch (err) {
    $('be-error').textContent = err.message;
    $('be-error').classList.remove('hidden');
  }
});

// Rules
$('add-rule-btn').addEventListener('click', () => {
  $('rule-modal-title').textContent = '新建分流策略';
  $('rule-form').reset();
  $('rl-id').value = '';
  $('rl-priority').value = '100';
  $('rl-stop').checked = true;
  $('rl-enabled').checked = true;
  renderRuleBackendCheckboxes([]);
  $('rl-error').classList.add('hidden');
  $('rule-modal').classList.remove('hidden');
});

$('rules-list').addEventListener('click', async (e) => {
  const btn = e.target.closest('[data-ract]');
  if (!btn) return;
  const r = rulesCache.find((x) => x.id === btn.dataset.id);
  if (!r) return;
  if (btn.dataset.ract === 'edit') {
    $('rule-modal-title').textContent = `编辑策略：${r.name}`;
    $('rl-id').value = r.id;
    $('rl-name').value = r.name;
    $('rl-priority').value = r.priority;
    $('rl-pattern').value = r.path_pattern;
    $('rl-min-size').value = r.min_size || 0;
    $('rl-max-size').value = r.max_size || 0;
    $('rl-stop').checked = r.stop_on_match;
    $('rl-enabled').checked = r.enabled;
    renderRuleBackendCheckboxes(r.backend_ids);
    $('rl-error').classList.add('hidden');
    $('rule-modal').classList.remove('hidden');
  } else if (btn.dataset.ract === 'delete') {
    if (!confirm(`确认删除策略「${r.name}」？`)) return;
    try { await api(`/api/v1/rules/${r.id}`, { method: 'DELETE' }); showToast('已删除分流策略'); await loadDestinations(); }
    catch (err) { showToast(err.message, 'error'); }
  }
});

$('rule-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  $('rl-error').classList.add('hidden');
  const id = $('rl-id').value;
  const backend_ids = Array.from(document.querySelectorAll('.rl-be-chk:checked')).map((el) => el.value);
  const body = { name: $('rl-name').value.trim(), path_pattern: $('rl-pattern').value.trim(), min_size: Number($('rl-min-size').value) || 0, max_size: Number($('rl-max-size').value) || 0, backend_ids, priority: Number($('rl-priority').value) || 100, stop_on_match: $('rl-stop').checked, enabled: $('rl-enabled').checked };
  try {
    if (id) { await api(`/api/v1/rules/${id}`, { method: 'PUT', body }); showToast('分流策略已更新'); }
    else { await api('/api/v1/rules', { method: 'POST', body }); showToast('分流策略已创建'); }
    $('rule-modal').classList.add('hidden');
    await loadDestinations();
  } catch (err) { $('rl-error').textContent = err.message; $('rl-error').classList.remove('hidden'); }
});

// Guard actions & forms
$('backup-manifest-btn').addEventListener('click', async () => {
  try {
    const res = await api('/api/v1/manifest/backup', { method: 'POST' });
    showToast(`灾难快照备份成功（${fmtBytes(res.size)}，上传 ${res.uploaded.length} 个云端）`);
    await loadGuard();
  } catch (e) { showToast(e.message, 'error'); }
});

$('open-recovery-btn').addEventListener('click', () => {
  $('rec-error').classList.add('hidden');
  $('rec-preview-box').classList.add('hidden');
  $('rec-apply-btn').disabled = true;
  lastPreviewOK = false;
  $('recovery-modal').classList.remove('hidden');
});

function buildRecoveryPayload() {
  const cfgText = $('rec-config-json').value.trim();
  return {
    driver_type: $('rec-driver').value,
    name: $('rec-name').value.trim() || 'recovered-primary',
    master_password: $('rec-master-pass').value,
    config: cfgText ? JSON.parse(cfgText) : {},
  };
}

$('rec-preview-btn').addEventListener('click', async () => {
  $('rec-error').classList.add('hidden');
  $('rec-preview-box').classList.add('hidden');
  $('rec-apply-btn').disabled = true;
  lastPreviewOK = false;
  try {
    const p = await api('/api/v1/recovery/preview', { method: 'POST', body: buildRecoveryPayload() });
    $('rec-preview-box').innerHTML = `<strong>快照解密校验通过</strong>（创建于 ${fmtTime(p.created_at)}）<div class="small muted">节点 ${p.node_count} · 版本 ${p.version_count} · 数据块 ${p.chunk_count} · 远端对象 ${p.object_count}</div>`;
    $('rec-preview-box').classList.remove('hidden');
    $('rec-apply-btn').disabled = false;
    lastPreviewOK = true;
  } catch (e) { $('rec-error').textContent = e.message; $('rec-error').classList.remove('hidden'); }
});

$('recovery-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  if (!lastPreviewOK) { showToast('请先点击「预览快照」验证凭证与主密码', 'error'); return; }
  if (!confirm('确认重建本机元数据索引并接管原加密密钥？')) return;
  try {
    const res = await api('/api/v1/recovery/apply', { method: 'POST', body: buildRecoveryPayload() });
    showToast(`裸机恢复完成：导入 ${res.stats.versions_imported} 个文件版本`);
    $('recovery-modal').classList.add('hidden');
    await refreshAll();
  } catch (err) { $('rec-error').textContent = err.message; $('rec-error').classList.remove('hidden'); }
});

$('ops-run-evict-btn').addEventListener('click', async () => {
  try {
    const res = await api('/api/v1/ops/evict', { method: 'POST' });
    showToast(`冷淘汰完成：释放 ${res.evicted_files} 个文件（${fmtBytes(res.evicted_bytes)}）`);
    await refreshAll();
  } catch (err) { showToast(err.message, 'error'); }
});

$('ops-run-gc-btn').addEventListener('click', async () => {
  try {
    const res = await api('/api/v1/ops/gc', { method: 'POST' });
    showToast(`GC 完成：清理版本 ${res.purged_versions}，重打包 ${res.compacted_packs}，回收 ${fmtBytes(res.reclaimed_bytes)}`);
    await refreshAll();
  } catch (err) { showToast(err.message, 'error'); }
});

$('ops-run-verify-btn').addEventListener('click', async () => {
  const full = $('verify-full-decrypt-chk').checked;
  try {
    const res = await api('/api/v1/ops/verify', { method: 'POST', body: { full_decrypt: full } });
    showToast(`巡检完成：检查 ${res.checked}，损坏 ${res.corrupted}，已自愈 ${res.healed}`);
    await loadGuard();
  } catch (err) { showToast(err.message, 'error'); }
});

$('ops-policy-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    await api('/api/v1/ops/policy', {
      method: 'PUT',
      body: {
        auto_evict_enabled: $('op-auto-evict').checked,
        max_local_bytes: (Number($('op-max-mb').value) || 0) * 1024 * 1024,
        disk_high_watermark_pct: Number($('op-high-pct').value) || 80,
        disk_low_watermark_pct: Number($('op-low-pct').value) || 60,
        evict_min_age_sec: (Number($('op-min-age-hr').value) || 0) * 3600,
        trash_retention_days: Number($('op-trash-days').value) || 0,
        keep_last_versions: Number($('op-keep-vers').value) || 5,
        compact_dead_ratio: Number($('op-dead-ratio').value) || 0.5,
        gc_enabled: $('op-gc-enabled').checked,
        verify_enabled: $('op-verify-enabled').checked,
        verify_full_decrypt: $('op-verify-full').checked,
        verify_auto_heal: $('op-verify-heal').checked,
      },
    });
    showToast('运维策略已保存并生效');
    await loadGuard();
  } catch (err) { showToast(err.message, 'error'); }
});

$('alerts-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    await api('/api/v1/settings/alerts', {
      method: 'PUT',
      body: { enabled: $('al-enabled').checked, webhook_url: $('al-webhook').value.trim(), telegram_bot_token: $('al-tg-token').value.trim(), telegram_chat_id: $('al-tg-chat').value.trim() },
    });
    showToast('通知设置已保存');
    await loadGuard();
  } catch (err) { showToast(err.message, 'error'); }
});

$('al-test-btn').addEventListener('click', async () => {
  try {
    const res = await api('/api/v1/settings/alerts/test', {
      method: 'POST',
      body: { enabled: true, webhook_url: $('al-webhook').value.trim(), telegram_bot_token: $('al-tg-token').value.trim(), telegram_chat_id: $('al-tg-chat').value.trim() },
    });
    if (res.ok) showToast('测试告警已发送');
    else showToast(`发送失败：${res.error}`, 'error');
  } catch (err) { showToast(err.message, 'error'); }
});

// Activity & Jobs
$('activity-mode-pills').addEventListener('click', (e) => {
  const btn = e.target.closest('[data-act-mode]');
  if (!btn) return;
  activityMode = btn.dataset.actMode;
  loadActivity();
});
$('jobs-filter').addEventListener('change', loadActivity);
$('refresh-activity-btn').addEventListener('click', loadActivity);
$('activity-list').addEventListener('click', async (e) => {
  const btn = e.target.closest('[data-retry-job]');
  if (!btn) return;
  try {
    await api(`/api/v1/jobs/${btn.dataset.retryJob}/retry`, { method: 'POST' });
    showToast('任务已重新入队');
    await refreshAll();
  } catch (err) { showToast(err.message, 'error'); }
});

bootstrap();
