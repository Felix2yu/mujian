import { ApiError, createHttpClient, defaultNormalize } from './http-client.ts';
import { enqueueMutation, parseQueueableMutation } from './offline-queue.js';

const API_BASE = '';
const OFFLINE_READ_MESSAGE = '当前处于离线状态，且没有可用的缓存数据';
const OFFLINE_ACTION_MESSAGE = '当前处于离线状态，该操作需要联网后使用';

function isOffline() {
  try {
    return typeof navigator !== 'undefined' && navigator.onLine === false;
  } catch {
    return false;
  }
}

function offlineError(code, message) {
  return new ApiError({ status: 0, code, message });
}

// 把传输层错误归一为可展示的中文提示：离线/超时/服务器不可达不再把浏览器
// 原生英文消息（如 Safari 的 "Fetch is aborted" / "Load failed"）直接透传到界面。
function normalizeError(err) {
  if (!(err instanceof ApiError)) {
    if (isOffline()) return offlineError('OFFLINE', OFFLINE_READ_MESSAGE);
    if (err instanceof TypeError) {
      return offlineError('NETWORK', '无法连接服务器，请检查网络后重试');
    }
    return err;
  }
  if (err.status !== 0) return err;
  if (err.code === 'OFFLINE' || err.code === 'OFFLINE_WRITE') return err;
  if (isOffline()) {
    return new ApiError({
      status: 0,
      code: 'OFFLINE',
      message: OFFLINE_READ_MESSAGE,
      body: err.body
    });
  }
  if (err.code === 'TIMEOUT') {
    return new ApiError({
      status: 0,
      code: 'TIMEOUT',
      message: '请求超时，请检查网络后重试',
      body: err.body
    });
  }
  if (err.code === 'ABORTED') return err;
  return new ApiError({
    status: 0,
    code: 'NETWORK',
    message: '无法连接服务器，请检查网络后重试',
    body: err.body
  });
}

// 不在离线队列支持范围内的写操作（批量、上传、档案维护等）仍直接拦下，
// 避免离线时经历一次无意义的网络等待后失败。
function assertOnlineForMutation(method) {
  if ((method || 'GET').toUpperCase() !== 'GET' && isOffline()) {
    throw offlineError('OFFLINE_WRITE', OFFLINE_ACTION_MESSAGE);
  }
}

// 传输层失败（断网/超时/无响应）才允许把更新、删除等幂等写操作转入离线队列；
// 服务端明确的 4xx/5xx 响应说明请求已送达，直接按失败展示。
function isRetryableTransportError(err) {
  return (
    err instanceof ApiError &&
    err.status === 0 &&
    (err.code === 'NETWORK' || err.code === 'TIMEOUT' || err.code === 'OFFLINE')
  );
}

function parseRequestBody(body) {
  if (typeof body !== 'string') return body ?? null;
  try {
    return JSON.parse(body);
  } catch {
    return null;
  }
}

// Optional bearer token (set on the settings page, stored locally). When the
// server enables MJ_AUTH_TOKEN, every API request must carry it; calendar
// clients get it appended to the ICS URL instead.
export function getAuthToken() {
  try {
    return localStorage.getItem('mujian:auth_token') || '';
  } catch (e) {
    return '';
  }
}

function authHeaders() {
  const t = getAuthToken();
  return t ? { 'X-Auth-Token': t } : {};
}

// 任意接口返回 401 时广播一次全局事件：布局层据此弹出全站令牌门，
// 覆盖「服务端启用/更换令牌后会话中途失效」的场景。
function markUnauthorized() {
  try {
    window.dispatchEvent(new CustomEvent('mujian:unauthorized'));
  } catch (e) {
    /* ignore */
  }
}

// 供令牌门校验输入：用给定令牌探测一个需要鉴权的轻量接口。
// 返回三态：ok=令牌有效；auth=服务端明确 401（令牌不对）；network=网络/服务异常。
// 区分 network 让离线启动时不会因为拿不到响应而把已保存令牌的用户挡在门外。
export async function probeAuthToken(token) {
  if (!token) return 'auth';
  try {
    const res = await fetch(`${API_BASE}/api/stats`, {
      credentials: 'same-origin',
      headers: { 'X-Auth-Token': token },
      signal: AbortSignal.timeout(5000)
    });
    if (res.ok) return 'ok';
    if (res.status === 401) return 'auth';
    return 'network';
  } catch (e) {
    return 'network';
  }
}

export async function verifyAuthToken(token) {
  return (await probeAuthToken(token)) === 'ok';
}

const httpClient = createHttpClient({
  // 保持本仓旧 request() 的 15s 默认超时；NDJSON 长连接走 streamRequest()。
  timeoutMs: 15000,
  credentials: 'same-origin',
  onUnauthorized: markUnauthorized,
  resolveErrorMessage: (ctx) => {
    const body = ctx.json;
    if (body && typeof body === 'object' && 'error' in body && body.error) {
      return String(body.error);
    }
    return undefined;
  },
  normalize: (ctx) => (ctx.status === 204 ? null : defaultNormalize(ctx))
});

async function request(path, options = {}) {
  const { headers, timeoutMs = 15000, method = 'GET', ...init } = options;
  const upper = String(method || 'GET').toUpperCase();
  const queueable = upper !== 'GET' ? parseQueueableMutation(upper, path) : null;

  // 离线时：可排队的记录写操作入本地队列并返回合成结果；其余写操作保持拦截。
  if (upper !== 'GET' && isOffline()) {
    if (queueable) {
      return enqueueMutation({
        ...queueable,
        method: upper,
        path,
        body: parseRequestBody(options.body)
      });
    }
    throw offlineError('OFFLINE_WRITE', OFFLINE_ACTION_MESSAGE);
  }

  try {
    return await httpClient.request(path, {
      ...init,
      method,
      timeoutMs,
      headers: {
        'Content-Type': 'application/json',
        ...authHeaders(),
        ...(headers || {})
      }
    });
  } catch (err) {
    const normalized = normalizeError(err);
    // 断网/无响应时：更新与删除（幂等）以及明确的连接失败新建转入离线队列；
    // 创建请求超时不入队，避免请求已到达服务端时重放产生重复记录。
    const canQueue =
      queueable &&
      isRetryableTransportError(normalized) &&
      (queueable.kind !== 'create' || normalized.code !== 'TIMEOUT');
    if (canQueue) {
      return enqueueMutation({
        ...queueable,
        method: upper,
        path,
        body: parseRequestBody(options.body)
      });
    }
    throw normalized;
  }
}

// multipart 不能手设 Content-Type：浏览器需要自动写入 boundary。
// 导入/上传可能处理大文件，显式关闭标准客户端的 15s 超时。
async function formRequest(path, form) {
  assertOnlineForMutation('POST');
  try {
    return await httpClient.request(path, {
      method: 'POST',
      body: form,
      headers: authHeaders(),
      timeoutMs: 0
    });
  } catch (err) {
    throw normalizeError(err);
  }
}

// Stream a request whose body is newline-delimited JSON (NDJSON). Each line is
// parsed and handed to onLine as soon as it arrives, so callers can render
// live progress. Resolves with the object carrying "done": true, or — for a
// legacy server that returns a single JSON object — with that object. Unlike
// request(), this does NOT impose a fixed client-side timeout, because the
// operations that use it (e.g. batch AVIF conversion) can legitimately run for
// minutes; the server flushes progress lines to keep the connection alive.
export async function streamRequest(path, options = {}, onLine) {
  assertOnlineForMutation((options && options.method) || 'POST');
  const url = `${API_BASE}${path}`;
  let res;
  try {
    res = await fetch(url, {
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json', ...authHeaders(), ...(options.headers || {}) },
      ...options
    });
  } catch (err) {
    throw normalizeError(err);
  }
  if (!res.ok) {
    if (res.status === 401) markUnauthorized();
    const err = await res.json().catch(() => ({ error: 'Request failed' }));
    throw new Error(err.error || 'Request failed');
  }
  // No streaming support (very old browser): fall back to a single JSON body.
  if (!res.body || typeof res.body.getReader !== 'function') {
    return res.json();
  }

  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let buffer = '';
  let lastObj = null;
  let finalResult = null;
  const handleLine = (raw) => {
    const line = raw.trim();
    if (!line) return;
    let obj;
    try {
      obj = JSON.parse(line);
    } catch {
      return;
    }
    lastObj = obj;
    if (onLine) onLine(obj);
    if (obj.done) finalResult = obj;
  };

  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    buffer += decoder.decode(value, { stream: true });
    let nl;
    while ((nl = buffer.indexOf('\n')) >= 0) {
      handleLine(buffer.slice(0, nl));
      buffer = buffer.slice(nl + 1);
    }
  }
  if (buffer.trim()) handleLine(buffer);
  return finalResult || lastObj;
}

export const api = {
  listRecords: async (params = {}) => {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(params)) {
      if (v !== '' && v != null) q.set(k, v);
    }
    const data = await request(`/api/records?${q.toString()}`);
    // 后端返回 {records: [...], total: N, search_truncated: bool}；兼容旧版返回纯数组
    if (Array.isArray(data)) {
      return { records: data, total: data.length, searchTruncated: false };
    }
    return {
      records: data.records ?? [],
      total: data.total ?? 0,
      searchTruncated: !!data.search_truncated
    };
  },
  // 地图专用精简投影：仅含带坐标的记录与地图渲染所需字段，
  // 体积约为 /api/records 全量响应的 1/12。
  mapPoints: async () => {
    const data = await request('/api/map/points');
    return Array.isArray(data) ? data : (data.points ?? []);
  },
  getRecord: (id) => request(`/api/records/${id}`),
  createRecord: (data) => request('/api/records', { method: 'POST', body: JSON.stringify(data) }),
  updateRecord: (id, data) =>
    request(`/api/records/${id}`, { method: 'PUT', body: JSON.stringify(data) }),
  deleteRecord: (id) => request(`/api/records/${id}`, { method: 'DELETE' }),
  batchUpdate: (ids, data) =>
    request('/api/records/batch', { method: 'POST', body: JSON.stringify({ ids, ...data }) }),
  batchDelete: (ids) =>
    request('/api/records/batch/delete', { method: 'POST', body: JSON.stringify({ ids }) }),
  alignVenues: () => request('/api/records/align-venues', { method: 'POST' }),

  // 费用补全：列出仍待确认（未填写 / 值为 0）的费用条目 + 全量概览计数。
  // 「已标记」的条目由服务端排除，不会再出现在其中。
  costPending: (limit) => {
    const q = new URLSearchParams();
    if (limit) q.set('limit', String(limit));
    const qs = q.toString();
    return request(`/api/costs/pending${qs ? `?${qs}` : ''}`);
  },
  // 批量确认。payload 两种写法：
  //   { ids: [...], field, action: 'zero'|'skip'|'amount', amount? }
  //   { items: [{ id, field, action, amount? }] }
  // dry_run: true 只回报将影响的规模，不落库。
  costReview: (payload) =>
    request('/api/costs/review', { method: 'POST', body: JSON.stringify(payload) }),
  // 撤销确认，使条目回到待确认清单。
  //   { ids: [...], field? }   撤销指定记录（field 省略 = 三个字段全撤）
  //   { all: true, field? }    撤销该字段（或全部）的所有标记
  costUnreview: (payload) =>
    request('/api/costs/unreview', { method: 'POST', body: JSON.stringify(payload) }),

  // 导入/恢复：dryRun 时不落库，只返回 { new_records, updated_records, skipped, issues, warnings }
  importRecords: (file, { dryRun = false } = {}) => {
    const form = new FormData();
    form.append('file', file);
    const qs = dryRun ? '?dry_run=1' : '';
    return formRequest(`/api/records/import${qs}`, form);
  },

  listCategories: () => request('/api/categories'),
  createCategory: (data) =>
    request('/api/categories', { method: 'POST', body: JSON.stringify(data) }),
  updateCategory: (id, data) =>
    request(`/api/categories/${id}`, { method: 'PUT', body: JSON.stringify(data) }),
  deleteCategory: (id) => request(`/api/categories/${id}`, { method: 'DELETE' }),
  reorderCategories: (ids) =>
    request('/api/categories/reorder', { method: 'POST', body: JSON.stringify({ ids }) }),

  listDramas: () => request('/api/dramas'),
  getDramaTree: () => request('/api/dramas/tree'),
  createDrama: (data) => request('/api/dramas', { method: 'POST', body: JSON.stringify(data) }),
  getDrama: (id) => request(`/api/dramas/${id}`),
  updateDrama: (id, data) =>
    request(`/api/dramas/${id}`, { method: 'PUT', body: JSON.stringify(data) }),
  deleteDrama: (id) => request(`/api/dramas/${id}`, { method: 'DELETE' }),
  reorderDramas: (ids) =>
    request('/api/dramas/reorder', { method: 'POST', body: JSON.stringify({ ids }) }),
  // 合并重复剧目：dryRun 时只返回影响面预览（source/target 场次、需改挂/去重的条数）。
  mergeDramas: (sourceID, targetID, { dryRun = true } = {}) =>
    request('/api/dramas/merge', {
      method: 'POST',
      body: JSON.stringify({ source_id: sourceID, target_id: targetID, dry_run: dryRun })
    }),
  createZhezi: (dramaId, data) =>
    request(`/api/dramas/${dramaId}/zhezis`, { method: 'POST', body: JSON.stringify(data) }),
  updateZhezi: (id, data) =>
    request(`/api/zhezis/${id}`, { method: 'PUT', body: JSON.stringify(data) }),
  deleteZhezi: (id) => request(`/api/zhezis/${id}`, { method: 'DELETE' }),
  reorderZhezis: (dramaId, ids) =>
    request(`/api/dramas/${dramaId}/zhezis/reorder`, {
      method: 'POST',
      body: JSON.stringify({ ids })
    }),

  listArtists: () => request('/api/artists'),
  getArtist: (id) => request(`/api/artists/${id}`),
  createArtist: (data) => request('/api/artists', { method: 'POST', body: JSON.stringify(data) }),
  updateArtist: (id, data) =>
    request(`/api/artists/${id}`, { method: 'PUT', body: JSON.stringify(data) }),
  deleteArtist: (id) => request(`/api/artists/${id}`, { method: 'DELETE' }),
  reorderArtists: (ids) =>
    request('/api/artists/reorder', { method: 'POST', body: JSON.stringify({ ids }) }),
  // 合并重复演员：dryRun 时只返回影响面预览。
  mergeArtists: (sourceID, targetID, { dryRun = true } = {}) =>
    request('/api/artists/merge', {
      method: 'POST',
      body: JSON.stringify({ source_id: sourceID, target_id: targetID, dry_run: dryRun })
    }),

  // 场馆层：以 records.address 为唯一真源的去重实体。
  listVenues: () => request('/api/venues'),
  // 同址合并：把 sourceIDs 对应的场馆并入 targetID，改写对应记录 address。
  // dryRun 时只返回影响面预览（records_repoint / aliases_added）。
  mergeVenues: (targetID, sourceIDs, { dryRun = true } = {}) =>
    request('/api/venues/merge', {
      method: 'POST',
      body: JSON.stringify({ target_id: targetID, source_ids: sourceIDs, dry_run: dryRun })
    }),
  // 重新同步场馆层与当前记录（新增未代表的地址、删除零记录行）。
  rescanVenues: () => request('/api/venues/rescan', { method: 'POST' }),
  // 破坏性删除的影响面预览（?dry_run=1）：返回受影响数量，不执行删除。
  // kind ∈ category | drama | artist | zhezi
  previewDelete: (kind, id) => request(`/api/${kind}s/${id}?dry_run=1`, { method: 'DELETE' }),

  getStats: () => request('/api/stats'),
  getDashboard: () => request('/api/dashboard'),
  getAnalytics: () => request('/api/analytics'),
  getYearlyReport: (year) => request(`/api/analytics/yearly${year ? `?year=${year}` : ''}`),
  getCalendar: (year, month) => request(`/api/calendar?year=${year}&month=${month}`),
  // 中国节假日（含调休补班）：按年返回，日历页用于渲染 休/班 角标。
  // 数据缺失时后端返回空 days，调用方静默降级。
  getHolidays: (year) => request(`/api/holidays?year=${year}`),
  // 时间冲突检测：找出与 [start, start+duration) 重叠的既有演出（仅提示用）。
  // start 为 unix 秒，duration 为分钟；exclude 传当前编辑记录的 id 排除自身。
  getTimeConflicts: ({ start, duration, exclude = '' }) => {
    const q = new URLSearchParams({ start: String(start), duration: String(duration || 0) });
    if (exclude) q.set('exclude', exclude);
    return request(`/api/records/conflicts?${q.toString()}`);
  },
  // ICS 订阅地址：服务端启用 token 鉴权时日历客户端无法带请求头，
  // 改以 ?token= 查询参数传递。extra 用于合并附加参数（如 dl=1），
  // 避免调用方手拼第二个 "?" 把 token 值污染掉。
  getICSUrl: (extra = {}) => {
    const q = new URLSearchParams();
    const t = getAuthToken();
    if (t) q.set('token', t);
    for (const [k, v] of Object.entries(extra)) {
      if (v !== '' && v != null) q.set(k, v);
    }
    const qs = q.toString();
    return `${API_BASE}/api/calendar.ics${qs ? `?${qs}` : ''}`;
  },

  getAutocomplete: (field) => request(`/api/autocomplete/${field}`),
  getByField: (field, value) => request(`/api/field/${field}/${encodeURIComponent(value)}`),

  getSettings: () => request('/api/settings'),
  updateSettings: (data) => request('/api/settings', { method: 'PUT', body: JSON.stringify(data) }),
  testS3Connection: (data) =>
    request('/api/settings/test-s3', { method: 'POST', body: JSON.stringify(data) }),
  // 货殖：测试连接（未落库，仅用表单值 + 已保存值合并后探测）
  testHuozhiConnection: (data) =>
    request('/api/settings/test-huozhi', { method: 'POST', body: JSON.stringify(data) }),
  // 货殖：演出详情页解析关联账单（含内建费用与最终采用值）
  getRecordBills: (id) => request(`/api/records/${id}/bills`),
  // 货殖：表单里按 ID 预览账单
  lookupHuozhiBills: (ids) =>
    request('/api/huozhi/bills', { method: 'POST', body: JSON.stringify({ ids }) }),

  // AI 填写：把粘贴的演出信息文本发给后端，由配置的模型提取结构化字段。
  aiParse: (text) => request('/api/ai/parse', { method: 'POST', body: JSON.stringify({ text }) }),

  backupRun: () => request('/api/backup/run', { method: 'POST' }),
  listRecordPhotos: (id) => request(`/api/records/${id}/photos`),
  addRecordPhoto: (id, key) =>
    request(`/api/records/${id}/photos`, { method: 'POST', body: JSON.stringify({ key }) }),
  deleteRecordPhoto: (id, pid) => request(`/api/records/${id}/photos/${pid}`, { method: 'DELETE' }),
  reorderRecordPhotos: (id, ids) =>
    request(`/api/records/${id}/photos/reorder`, { method: 'POST', body: JSON.stringify({ ids }) }),
  listDeletedRecords: () => request('/api/records/deleted'),
  restoreRecord: (id) => request(`/api/records/${id}/restore`, { method: 'POST' }),
  purgeRecord: (id) => request(`/api/records/${id}/purge`, { method: 'DELETE' }),
  purgeRecordsTrash: () => request('/api/records/trash/purge', { method: 'POST' }),
  backupList: () => request('/api/backup/list'),
  // 下载类直链（浏览器导航，无法带 X-Auth-Token 请求头）：与 ICS 订阅
  // 同理，服务端启用 token 鉴权时改以 ?token= 查询参数传递，否则后端返回
  // 401，浏览器会把 {"error":"unauthorized"} 存成下载文件。
  backupDownloadUrl: (file) => {
    const q = new URLSearchParams({ file });
    const t = getAuthToken();
    if (t) q.set('token', t);
    return `${API_BASE}/api/backup/download?${q.toString()}`;
  },
  backupRestoreFrom: (file) =>
    request('/api/backup/restore-from', { method: 'POST', body: JSON.stringify({ file }) }),
  backupDelete: (file) =>
    request(`/api/backup?file=${encodeURIComponent(file)}`, { method: 'DELETE' }),
  // 批量清理：裁剪到最新 keep 份 / 清空全部（历史快照堆积上千份时的收口手段）
  backupPrune: (keep) =>
    request('/api/backup/prune', { method: 'POST', body: JSON.stringify({ keep }) }),
  backupDeleteAll: () => request('/api/backup/all', { method: 'DELETE' }),

  uploadFile: (file) => {
    const form = new FormData();
    form.append('file', file);
    return formRequest('/api/upload', form);
  },

  // 同 backupDownloadUrl：导出直链也要带 ?token= 才能通过鉴权。
  getExportUrl: (format = '') => {
    const q = new URLSearchParams();
    if (format) q.set('format', format);
    const t = getAuthToken();
    if (t) q.set('token', t);
    const qs = q.toString();
    return `${API_BASE}/api/export${qs ? `?${qs}` : ''}`;
  },

  // signal 可选：调用方（如封面选择器）在发起新请求时可取消上一次，避免
  // 结果乱序回来覆盖新数据。注意它会替换 request() 内置的 15s 超时，
  // 因此调用方需要自己保证最终会 abort。
  listCovers: (params = {}, signal) => {
    const qs = new URLSearchParams();
    for (const [k, v] of Object.entries(params)) {
      if (v !== '' && v != null) qs.set(k, v);
    }
    return request(`/api/covers?${qs.toString()}`, signal ? { signal } : {});
  },
  getCoverDuplicates: () => request('/api/covers/duplicates'),
  mergeCovers: (hashes) =>
    request('/api/covers/merge', { method: 'POST', body: JSON.stringify({ hashes }) }),
  getCoverOrphans: () => request('/api/covers/orphans'),
  cleanupCovers: (payload) =>
    request('/api/covers/cleanup', { method: 'POST', body: JSON.stringify(payload) }),
  purgeTrash: () => request('/api/covers/trash/purge', { method: 'POST' }),
  regenerateThumbs: (onProgress) =>
    streamRequest('/api/covers/thumbs', { method: 'POST' }, onProgress),
  convertCover: (key, format) =>
    request('/api/covers/convert', { method: 'POST', body: JSON.stringify({ key, format }) }),
  migrateCoversToS3: (onProgress) =>
    streamRequest('/api/storage/migrate-to-s3', { method: 'POST' }, onProgress),
  convertBatchCovers: (format, onProgress) =>
    streamRequest(
      '/api/covers/convert-batch',
      { method: 'POST', body: JSON.stringify({ format }) },
      onProgress
    )
};

// ---- S3-aware cover URL resolution ----
let storageInfo = { storage_type: 'local', s3_public_url: '' };
let storageLoaded = false;

async function ensureStorageInfo() {
  if (storageLoaded) return;
  try {
    const s = await request('/api/settings');
    storageInfo = s || storageInfo;
  } catch (e) {
    /* keep local defaults */
  }
  storageLoaded = true;
}

export async function initStorageInfo() {
  await ensureStorageInfo();
}

// Drop the cached storage info so subsequent coverUrl() calls re-read
// /api/settings. Used after saving settings on the settings page.
export function resetStorageInfo() {
  storageLoaded = false;
}

export function coverUrl(coverFile) {
  if (!coverFile) return '';
  // A data: URI (or raw base64, e.g. "/9j/...") is already renderable by the
  // browser; never prepend /uploads/ to it (that yields a bogus URL + 500).
  if (coverFile.startsWith('data:')) return coverFile;
  if (isRawBase64(coverFile)) return `data:image/jpeg;base64,${coverFile.replace(/^\//, '')}`;
  if (coverFile.startsWith('http')) return coverFile;
  if (coverFile.startsWith('/uploads/')) return `${API_BASE}${coverFile}`;
  if (storageInfo.storage_type === 's3' && storageInfo.s3_public_url) {
    return `${storageInfo.s3_public_url}/${coverFile}`;
  }
  return `${API_BASE}/uploads/${coverFile}`;
}

// isRawBase64 reports whether the value looks like a bare base64-encoded image
// (legacy data where the whole cover was stored in the field instead of a
// storage key). Such values are long, contain only base64 alphabet chars, and
// are not a storage key (no "covers/" prefix, no dot+extension segment).
function isRawBase64(v) {
  if (v.length < 200) return false;
  if (v.startsWith('/uploads/') || v.startsWith('covers/') || v.includes('/')) return false;
  return /^[A-Za-z0-9+/=]+\/?[A-Za-z0-9+/=]*$/.test(v);
}

export function formatCurrency(amount, currency) {
  const c = currency || 'CNY';
  const symbol = c === 'CNY' ? '¥' : c + ' ';
  return symbol + (Number(amount) || 0).toFixed(2);
}

export function formatDate(ts) {
  if (!ts) return '';
  const d = new Date(ts * 1000);
  const pad = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}
