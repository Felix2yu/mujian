// 离线写队列：把离线（或断网）时的记录写操作持久化到 localStorage，
// 先乐观更新本地缓存让界面即时反映，联网后按顺序重放。
//
// 支持范围：记录的新增（POST /api/records）、完整更新（PUT /api/records/{id}，
// 覆盖评分、状态切换与编辑表单）、删除（DELETE /api/records/{id}）。
// 批量操作、照片上传、导入导出、设置与档案维护仍要求联网。

const QUEUE_KEY = 'mujian:offline_queue';
const ID_MAP_KEY = 'mujian:offline_idmap';
const LOCK_KEY = 'mujian:offline_sync_lock';
const DATA_CACHE = 'mujian-data';
const LOCK_TTL_MS = 15000;
const SYNC_TIMEOUT_MS = 15000;

const TAB_ID = `tab_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 8)}`;
let tempSeq = 0;
let syncing = false;
let retryTimer = null;

function hasWindow() {
  return typeof window !== 'undefined';
}

function emit(name, detail) {
  if (!hasWindow()) return;
  try {
    window.dispatchEvent(new CustomEvent(name, { detail }));
  } catch {
    /* ignore */
  }
}

function isOfflineNow() {
  try {
    return typeof navigator !== 'undefined' && navigator.onLine === false;
  } catch {
    return false;
  }
}

function authHeaders() {
  try {
    const token = localStorage.getItem('mujian:auth_token') || '';
    return token ? { 'X-Auth-Token': token } : {};
  } catch {
    return {};
  }
}

function readJSON(key, fallback) {
  try {
    const raw = localStorage.getItem(key);
    if (!raw) return fallback;
    const value = JSON.parse(raw);
    return value ?? fallback;
  } catch {
    return fallback;
  }
}

function writeJSON(key, value) {
  try {
    localStorage.setItem(key, JSON.stringify(value));
  } catch {
    /* 存储不可用（隐私模式/配额）时静默失败，调用方仍按成功返回 */
  }
}

function readQueue() {
  const q = readJSON(QUEUE_KEY, []);
  return Array.isArray(q) ? q : [];
}

function writeQueue(queue) {
  writeJSON(QUEUE_KEY, queue);
}

export function getPendingCount() {
  return readQueue().length;
}

export function isQueueSyncing() {
  return syncing;
}

function sameId(a, b) {
  return String(a) === String(b);
}

function detailIdFromPath(pathname) {
  const match = /^\/api\/records\/([^/]+)$/.exec(pathname || '');
  if (!match) return null;
  try {
    return decodeURIComponent(match[1]);
  } catch {
    return match[1];
  }
}

// 解析可排队的小范围写操作；其余写操作仍按「需联网」处理。
export function parseQueueableMutation(method, path) {
  const m = String(method || '').toUpperCase();
  if (m === 'POST' && path === '/api/records') return { kind: 'create', recordId: null };
  // 记录 id 是服务端生成的 UUID 字符串（兼容数字 id）
  const recordId = detailIdFromPath(path);
  if (recordId) {
    if (m === 'PUT') return { kind: 'update', recordId };
    if (m === 'DELETE') return { kind: 'delete', recordId };
  }
  return null;
}

function makeTempId() {
  tempSeq = (tempSeq + 1) % 100;
  return -(Date.now() * 100 + tempSeq);
}

function makeOpId() {
  return `op_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 8)}`;
}

// 合成响应上附加的本地标记不能回传给服务端
function stripLocalFlags(obj) {
  if (!obj || typeof obj !== 'object') return obj;
  const { __offlineQueued, __offlinePending, ...rest } = obj;
  return rest;
}

function describeOp(op) {
  if (op.kind === 'create') return `新增记录「${op.body?.name || '未命名'}」`;
  if (op.kind === 'update') {
    const name = op.body?.name ? `「${op.body.name}」` : `#${op.recordId}`;
    return `修改记录${name}`;
  }
  return `删除记录 #${op.recordId}`;
}

function buildSyntheticRecord(body, tempId) {
  return {
    ...body,
    id: tempId,
    artist_ids: body.artist_ids || [],
    categoryNames: body.categoryNames?.length
      ? body.categoryNames
      : body.categoryName
        ? [body.categoryName]
        : [],
    categoryName: body.categoryName || body.categoryNames?.[0] || '',
    rating: body.rating ?? 0,
    active_status: body.active_status ?? 0,
    __offlinePending: true,
    __offlineQueued: true
  };
}

// 让缓存里的列表 / 详情先反映本地修改，离线刷新页面后仍能看到最新数据。
// 失败不影响入队结果（联网后重放会以服务端数据为准）。
async function patchCaches(op) {
  if (typeof caches === 'undefined') return;
  let cache;
  try {
    cache = await caches.open(DATA_CACHE);
  } catch {
    return;
  }
  let keys;
  try {
    keys = await cache.keys();
  } catch {
    return;
  }
  for (const req of keys) {
    let url;
    try {
      url = new URL(req.url);
    } catch {
      continue;
    }
    const isList = url.pathname === '/api/records';
    const keyId = detailIdFromPath(url.pathname);
    if (!isList && !keyId) continue;

    if (keyId) {
      if (op.kind === 'update' && sameId(keyId, op.recordId)) {
        const res = await cache.match(req);
        if (!res) continue;
        let data;
        try {
          data = await res.json();
        } catch {
          continue;
        }
        if (!data || typeof data !== 'object') continue;
        await putJson(cache, req, { ...data, ...op.body, id: data.id ?? op.recordId });
      } else if (op.kind === 'delete' && sameId(keyId, op.recordId)) {
        await cache.delete(req);
      }
      continue;
    }

    // 列表缓存：列表查询可能带筛选，按是否存在目标记录决定是否修改
    const res = await cache.match(req);
    if (!res) continue;
    let data;
    try {
      data = await res.json();
    } catch {
      continue;
    }
    const list = Array.isArray(data) ? data : data?.records;
    if (!Array.isArray(list)) continue;

    let nextRecords = null;
    if (op.kind === 'update') {
      let changed = false;
      const mapped = list.map((r) => {
        if (!sameId(r.id, op.recordId)) return r;
        changed = true;
        return { ...r, ...op.body, id: r.id, __offlinePending: false, __offlineQueued: false };
      });
      if (changed) nextRecords = mapped;
    } else if (op.kind === 'delete') {
      const filtered = list.filter((r) => !sameId(r.id, op.recordId));
      if (filtered.length !== list.length) nextRecords = filtered;
    } else if (op.kind === 'create') {
      // 只插入无筛选的第一页，避免把新记录塞进不符合条件的筛选结果
      const params = url.searchParams;
      const hasFilter = [...params.keys()].some((k) => k !== 'offset' && k !== 'limit');
      const offset = Number(params.get('offset') || 0);
      if (!hasFilter && offset === 0 && !list.some((r) => sameId(r.id, op.tempId))) {
        nextRecords = [op.synthetic, ...list];
      }
    }
    if (!nextRecords) continue;

    if (Array.isArray(data)) {
      await putJson(cache, req, nextRecords);
    } else {
      let total = data.total ?? list.length;
      if (op.kind === 'create') total += 1;
      else if (op.kind === 'delete' && nextRecords.length < list.length)
        total = Math.max(0, total - 1);
      await putJson(cache, req, { ...data, records: nextRecords, total });
    }
  }
}

async function putJson(cache, req, data) {
  try {
    await cache.put(
      req,
      new Response(JSON.stringify(data), {
        status: 200,
        headers: { 'Content-Type': 'application/json; charset=utf-8' }
      })
    );
  } catch {
    /* ignore */
  }
}

async function rewriteListCaches(transform) {
  if (typeof caches === 'undefined') return;
  let cache;
  try {
    cache = await caches.open(DATA_CACHE);
  } catch {
    return;
  }
  let keys;
  try {
    keys = await cache.keys();
  } catch {
    return;
  }
  for (const req of keys) {
    let url;
    try {
      url = new URL(req.url);
    } catch {
      continue;
    }
    if (url.pathname !== '/api/records') continue;
    const res = await cache.match(req);
    if (!res) continue;
    let data;
    try {
      data = await res.json();
    } catch {
      continue;
    }
    const list = Array.isArray(data) ? data : data?.records;
    if (!Array.isArray(list)) continue;
    const transformed = transform(list);
    if (!transformed) continue;
    if (Array.isArray(data)) await putJson(cache, req, transformed);
    else await putJson(cache, req, { ...data, records: transformed });
  }
}

async function deleteDetailCache(recordId) {
  if (typeof caches === 'undefined') return;
  try {
    const cache = await caches.open(DATA_CACHE);
    const keys = await cache.keys();
    for (const req of keys) {
      try {
        const url = new URL(req.url);
        if (sameId(detailIdFromPath(url.pathname), recordId)) await cache.delete(req);
      } catch {
        /* ignore */
      }
    }
  } catch {
    /* ignore */
  }
}

// 服务端返回最终记录后，用服务端数据覆盖本地缓存（详情 + 列表）
async function applyServerRecord(recordId, serverRecord) {
  if (!serverRecord) return;
  if (typeof caches === 'undefined') return;
  try {
    const cache = await caches.open(DATA_CACHE);
    const keys = await cache.keys();
    for (const req of keys) {
      let url;
      try {
        url = new URL(req.url);
      } catch {
        continue;
      }
      const isDetail = sameId(detailIdFromPath(url.pathname), recordId);
      if (isDetail || url.pathname === '/api/records') {
        const res = await cache.match(req);
        if (!res) continue;
        let data;
        try {
          data = await res.json();
        } catch {
          continue;
        }
        if (isDetail) {
          if (data && typeof data === 'object') {
            await putJson(cache, req, { ...data, ...serverRecord, id: data.id ?? recordId });
          }
          continue;
        }
        const list = Array.isArray(data) ? data : data?.records;
        if (!Array.isArray(list)) continue;
        const mapped = list.map((r) =>
          sameId(r.id, recordId)
            ? {
                ...r,
                ...serverRecord,
                id: recordId,
                __offlinePending: false,
                __offlineQueued: false
              }
            : r
        );
        if (Array.isArray(data)) await putJson(cache, req, mapped);
        else await putJson(cache, req, { ...data, records: mapped });
      }
    }
  } catch {
    /* ignore */
  }
}

async function replaceTempInCaches(tempId, serverRecord) {
  if (!serverRecord) return;
  await rewriteListCaches((list) =>
    list.map((r) =>
      sameId(r.id, tempId)
        ? {
            ...r,
            ...serverRecord,
            id: serverRecord.id,
            __offlinePending: false,
            __offlineQueued: false
          }
        : r
    )
  );
}

async function removeTempFromCaches(tempId) {
  await rewriteListCaches((list) => {
    const filtered = list.filter((r) => !sameId(r.id, tempId));
    return filtered.length === list.length ? null : filtered;
  });
}

function saveIdMap(tempId, realId) {
  const map = readJSON(ID_MAP_KEY, {});
  map[String(tempId)] = realId;
  writeJSON(ID_MAP_KEY, map);
}

export function resolveOfflineId(id) {
  if (!String(id).startsWith('-')) return id;
  const map = readJSON(ID_MAP_KEY, {});
  return map[String(id)] ?? null;
}

// 入队并返回与在线响应同形的合成结果，调用方可继续走成功分支（乐观更新）。
export async function enqueueMutation({ kind, recordId, method, path, body }) {
  let queue = readQueue();
  const now = Date.now();
  const cleanBody = stripLocalFlags(body);
  let op;
  let synthetic;

  if (kind === 'create') {
    const tempId = makeTempId();
    synthetic = buildSyntheticRecord(cleanBody || {}, tempId);
    op = {
      id: makeOpId(),
      kind,
      method,
      path,
      body: cleanBody,
      recordId: null,
      tempId,
      synthetic,
      createdAt: now,
      label: describeOp({ kind, body: cleanBody })
    };
    queue.push(op);
  } else if (kind === 'update') {
    synthetic = { ...(cleanBody || {}), id: recordId, __offlineQueued: true };
    op = {
      id: makeOpId(),
      kind,
      method,
      path,
      body: cleanBody,
      recordId,
      createdAt: now,
      label: describeOp({ kind, recordId, body: cleanBody })
    };
    // 同一条记录多次修改只保留最后一次（payload 为完整记录）
    queue = queue.filter((x) => !(x.kind === 'update' && x.recordId === recordId));
    queue.push(op);
  } else {
    synthetic = { ok: true, __offlineQueued: true };
    op = {
      id: makeOpId(),
      kind,
      method,
      path,
      body: undefined,
      recordId,
      createdAt: now,
      label: describeOp({ kind, recordId })
    };
    queue = queue.filter((x) => !(x.recordId === recordId && x.kind !== 'create'));
    queue.push(op);
  }

  writeQueue(queue);
  try {
    await patchCaches(op);
  } catch {
    /* 缓存补丁失败不阻塞入队 */
  }
  emit('mujian:offline-queue-change', { pending: queue.length, syncing });

  if (!isOfflineNow()) scheduleRetry(3000);
  return synthetic;
}

function scheduleRetry(delay = 15000) {
  if (retryTimer) return;
  retryTimer = setTimeout(() => {
    retryTimer = null;
    if (!isOfflineNow() && readQueue().length) flushOfflineQueue();
  }, delay);
}

function acquireSyncLock() {
  const now = Date.now();
  const lock = readJSON(LOCK_KEY, null);
  if (lock && lock.owner !== TAB_ID && now - (lock.ts || 0) < LOCK_TTL_MS) return false;
  writeJSON(LOCK_KEY, { owner: TAB_ID, ts: now });
  return true;
}

function refreshSyncLock() {
  writeJSON(LOCK_KEY, { owner: TAB_ID, ts: Date.now() });
}

function releaseSyncLock() {
  const lock = readJSON(LOCK_KEY, null);
  if (lock && lock.owner === TAB_ID) {
    try {
      localStorage.removeItem(LOCK_KEY);
    } catch {
      /* ignore */
    }
  }
}

async function errorMessageFromResponse(res) {
  try {
    const data = await res.json();
    if (data && typeof data === 'object' && data.error) return String(data.error);
  } catch {
    /* ignore */
  }
  return `服务器返回 ${res.status}`;
}

// 重放离线队列：按入队顺序提交；网络类失败保留队列等待下次重试，
// 4xx 永久错误跳过并汇总提示，401 触发全局令牌门。
export async function flushOfflineQueue() {
  if (syncing) return { synced: 0, failed: 0, pending: getPendingCount() };
  if (isOfflineNow()) return { synced: 0, failed: 0, pending: getPendingCount() };
  let queue = readQueue();
  if (!queue.length) return { synced: 0, failed: 0, pending: 0 };
  if (!acquireSyncLock()) return { synced: 0, failed: 0, pending: queue.length };

  syncing = true;
  emit('mujian:offline-queue-change', { pending: queue.length, syncing: true });
  let synced = 0;
  const failures = [];
  let stoppedByNetwork = false;

  try {
    while (queue.length) {
      refreshSyncLock();
      const op = queue[0];
      let res;
      try {
        res = await fetch(op.path, {
          method: op.method,
          credentials: 'same-origin',
          headers: { 'Content-Type': 'application/json', ...authHeaders() },
          body: op.body !== undefined ? JSON.stringify(op.body) : undefined,
          signal: AbortSignal.timeout(SYNC_TIMEOUT_MS)
        });
      } catch {
        stoppedByNetwork = true;
        break;
      }

      if (res.status === 401) {
        try {
          window.dispatchEvent(new CustomEvent('mujian:unauthorized'));
        } catch {
          /* ignore */
        }
        break;
      }

      if (!res.ok) {
        if (res.status >= 400 && res.status < 500 && res.status !== 408 && res.status !== 429) {
          const msg = await errorMessageFromResponse(res);
          failures.push(`${op.label}：${msg}`);
          queue.shift();
          writeQueue(queue);
          if (op.kind === 'create') await removeTempFromCaches(op.tempId);
          else if (op.recordId) await deleteDetailCache(op.recordId);
          continue;
        }
        // 5xx / 408 / 429 视为临时故障，保留队列稍后重试
        stoppedByNetwork = true;
        break;
      }

      let data = null;
      if (res.status !== 204) {
        try {
          data = await res.json();
        } catch {
          data = null;
        }
      }
      if (op.kind === 'create' && data && data.id) {
        saveIdMap(op.tempId, data.id);
        await replaceTempInCaches(op.tempId, data);
      } else if (op.kind === 'update' && op.recordId) {
        await applyServerRecord(op.recordId, data || op.body);
      } else if (op.kind === 'delete' && op.recordId) {
        await deleteDetailCache(op.recordId);
      }
      queue.shift();
      writeQueue(queue);
      synced += 1;
    }
  } finally {
    syncing = false;
    releaseSyncLock();
  }

  if (synced > 0) emit('mujian:offline-queue-synced', { count: synced });
  if (failures.length) {
    emit('mujian:offline-queue-failed', { count: failures.length, messages: failures });
  }
  emit('mujian:offline-queue-change', { pending: queue.length, syncing: false });
  if (stoppedByNetwork && queue.length) scheduleRetry();
  return { synced, failed: failures.length, pending: queue.length };
}
