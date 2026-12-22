const BUILD_VERSION = '__BUILD_VERSION__';
const PRECACHE_ASSETS = __PRECACHE_ASSETS__;
const STATIC_CACHE = 'mujian-static-' + BUILD_VERSION;
// 固定名称缓存：不随 BUILD_VERSION 变化，跨部署持久保留
const COVERS_CACHE = 'mujian-covers'; // 封面/缩略图
const DATA_CACHE = 'mujian-data'; // API 数据（列表/分类/设置等）

// 每次部署 BUILD_VERSION 随 git sha 变化，浏览器会检测到 sw.js 字节变化并重新
// 安装本 SW；install 先把当前构建的全部静态产物（JS/CSS/图标/路由 chunk）写进
// 新的版本化缓存，activate 再删除旧版本缓存，避免「新外壳引用已被删除的旧 chunk」
// 导致离线白屏。COVERS_CACHE / DATA_CACHE 刻意不带版本号，不被清理，
// 这样重新部署后离线仍能看到封面缩略图和上次加载过的列表数据。

// 持久数据缓存的条目上限：API 响应会随搜索/筛选参数不断产生新条目，
// 不设上限会长期无限增长，超出浏览器配额后被整体回收。
const MAX_DATA_ENTRIES = 200;
// 封面缓存条目上限：避免逐页浏览/预取让缓存无限膨胀。
const MAX_COVERS_ENTRIES = 300;

// 不接入 SW 缓存的端点：导出 ZIP/ICS、备份下载、性能上报体积大或每次内容都不同，
// 直接放行给浏览器网络，既不写入 Cache Storage，也不在离线时返回旧文件。
const API_NO_CACHE = new Set([
  '/api/export',
  '/api/calendar.ics',
  '/api/backup/download',
  '/api/metrics/client'
]);

// 有缓存时，网络最多等这么久就回落缓存（后台网络请求继续并更新缓存）；
// 远小于前端 15s 的请求超时，避免离线/弱网等到被前端 abort 才发现缓存。
const API_CACHE_TIMEOUT_MS = 3000;
// 无缓存可用时，网络最多等这么久，避免游标卡死到前端超时。
const API_OFFLINE_TIMEOUT_MS = 10000;

// 首屏必需接口：settings 免鉴权，其余接口在没有 token 的部署里可预热；
// 启用鉴权时由页面通过 SET_AUTH_TOKEN 消息补齐 token 后重新预热。
const WARM_API = [
  '/api/settings',
  '/api/categories',
  '/api/stats',
  '/api/records?offset=0&limit=30'
];

// 预取封面缩略图数量上限（并发受限，且在 activate 之后后台执行，不阻塞安装/接管）
const PREFETCH_COVER_LIMIT = 24;
const PREFETCH_CONCURRENCY = 4;

// 页面通过 postMessage 同步的访问令牌，仅保存在 SW 内存中，不写入 Cache/Storage。
let authToken = '';
let tokenSynced = false;
let coversPrefetching = false;

// 把一个 cover 字段值解析为可走同源 /uploads/ 预缓存的请求路径；
// 内联 data:/裸 base64、跨域（S3）或非法值返回 null（跳过）。
// storageType 来自 /api/settings，'s3' 时封面走 s3_public_url（跨域），SW 不缓存。
function coverUploadUrl(value, storageType) {
  if (!value) return null;
  if (value.startsWith('data:')) return null; // 内联，无需网络
  if (value.startsWith('http')) return null; // 跨域（如 S3），SW 不缓存
  if (storageType === 's3') return null; // S3 走 s3_public_url，跨域
  // 本地存储：coverThumb/coverFile 形如 "covers/xxx.thumb.avif"
  const key = value.startsWith('/uploads/')
    ? value.slice('/uploads/'.length)
    : value.replace(/^\//, '');
  if (!key || key.indexOf('.') === -1) return null; // 裸 base64 无扩展名，跳过
  return '/uploads/' + key;
}

function swFetch(url, token) {
  const headers = {};
  const t = token !== undefined ? token : authToken;
  if (t) headers['X-Auth-Token'] = t;
  return fetch(url, { headers });
}

// install：预缓存当前构建的全部静态产物 + 预热首屏接口。
// 封面预取放到 activate 之后后台执行，避免串行抓取拖慢 SW 接管。
self.addEventListener('install', (event) => {
  event.waitUntil(
    (async () => {
      const cache = await caches.open(STATIC_CACHE);
      const urls = Array.from(new Set(['/', ...PRECACHE_ASSETS]));
      // 逐项缓存：单个资源 404/网络抖动不导致 addAll 整体原子失败。
      await Promise.all(
        urls.map(async (url) => {
          try {
            const resp = await fetch(new Request(url, { cache: 'reload' }));
            if (resp && resp.ok) await cache.put(url, resp);
          } catch (_) {
            /* 单个资源失败：安装继续，在线使用时会由 fetch 兜底 */
          }
        })
      );
      await warmApiCache('').catch(() => {});
      // 不自动 skipWaiting：等前端提示用户刷新后再接管，避免开着不关的页面被强制刷新
    })()
  );
});

// 预热首屏必需的 API 到持久缓存。注意：SW 内部发起的 fetch 不会触发自身的
// fetch 事件，因此必须显式写入，不能依赖运行时拦截。
async function warmApiCache(token) {
  const cache = await caches.open(DATA_CACHE);
  for (const url of WARM_API) {
    try {
      const resp = await swFetch(url, token);
      const pathname = new URL(url, self.location.origin).pathname;
      if (resp && resp.ok && isCacheableApi(resp, pathname)) {
        await cache.put(url, resp.clone());
      }
    } catch (_) {
      /* 离线或接口异常，跳过 */
    }
  }
  await pruneCache(cache, MAX_DATA_ENTRIES);
}

// 后台预取最近若干条记录的封面缩略图进 COVERS_CACHE（持久、跨部署）。
async function prefetchCovers() {
  if (coversPrefetching) return;
  coversPrefetching = true;
  try {
    // 1) 读取存储类型，S3 跨域不可缓存则直接返回
    let storageType = 'local';
    try {
      const resp = await swFetch('/api/settings');
      if (resp && resp.ok) {
        const s = await resp.json();
        if (s && s.storage_type) storageType = s.storage_type;
      }
    } catch (_) {
      /* 离线/失败：按本地处理 */
    }
    if (storageType === 's3') return;

    // 2) 拉取最近记录列表，收集封面缩略图 URL
    const res = await swFetch('/api/records?limit=40');
    if (!res.ok) return;
    const data = await res.json();
    const recs = Array.isArray(data) ? data : data.records || [];
    if (!recs.length) return;

    const cache = await caches.open(COVERS_CACHE);
    const seen = new Set();
    const urls = [];
    for (const r of recs) {
      if (urls.length >= PREFETCH_COVER_LIMIT) break;
      const val = r.coverThumb || r.coverFile || '';
      const url = coverUploadUrl(val, storageType);
      if (!url || seen.has(url)) continue;
      seen.add(url);
      urls.push(url);
    }
    // 并发受限抓取，单条失败（404/网络抖动）不中断整体预取
    let cursor = 0;
    const worker = async () => {
      for (;;) {
        const i = cursor++;
        if (i >= urls.length) return;
        try {
          const resp = await fetch(urls[i]);
          if (resp && resp.ok) await cache.put(urls[i], resp.clone());
        } catch (_) {
          /* 跳过该封面 */
        }
      }
    };
    await Promise.all(
      Array.from({ length: Math.min(PREFETCH_CONCURRENCY, urls.length) }, () => worker())
    );
    await pruneCache(cache, MAX_COVERS_ENTRIES);
  } catch (_) {
    /* 预取失败不影响主流程 */
  } finally {
    coversPrefetching = false;
  }
}

// 把缓存裁剪到 max 条：keys() 按写入顺序返回（最旧在前），删掉多余的旧条目。
async function pruneCache(cache, max) {
  try {
    const keys = await cache.keys();
    if (keys.length <= max) return;
    for (let i = 0; i < keys.length - max; i++) {
      await cache.delete(keys[i]);
    }
  } catch (_) {
    /* 裁剪失败不影响主流程 */
  }
}

self.addEventListener('activate', (event) => {
  event.waitUntil(
    caches
      .keys()
      .then((keys) =>
        Promise.all(
          // 保留当前版本静态缓存与两个持久缓存，删除其余所有旧缓存（含旧版本 STATIC）
          keys
            .filter((key) => key !== STATIC_CACHE && key !== COVERS_CACHE && key !== DATA_CACHE)
            .map((key) => caches.delete(key))
        )
      )
      .then(() => self.clients.claim())
      .then(() => {
        // 激活已完成；封面预取后台进行，不阻塞接管。
        prefetchCovers().catch(() => {});
      })
  );
});

self.addEventListener('fetch', (event) => {
  const { request } = event;
  if (request.method !== 'GET') return; // 写操作（POST/PUT/DELETE）绝不缓存，直接走网络

  const url = new URL(request.url);
  // 跨域资源（如地图瓦片、S3 封面）不接管，直接走网络
  if (url.origin !== self.location.origin) return;

  // 大文件/每次都变的导出与订阅端点完全不拦截，避免缓存膨胀与离线旧文件
  if (API_NO_CACHE.has(url.pathname)) return;

  // 封面/上传图片：COVERS_CACHE，cache-first + 后台刷新
  if (url.pathname.startsWith('/uploads/')) {
    event.respondWith(serveCover(request));
    return;
  }

  // API：网络优先，带超时竞速；失败/超时回落精确匹配的缓存
  if (url.pathname.startsWith('/api/')) {
    event.respondWith(serveApi(request, url));
    return;
  }

  // 导航请求：直接返回预缓存的外壳（SPA fallback），离线秒开
  if (request.mode === 'navigate') {
    event.respondWith(serveNavigation(request));
    return;
  }

  // 静态资源：cache-first（构建产物带 hash，且随 BUILD_VERSION 整体更新）
  event.respondWith(serveStatic(request, url));
});

function isSwOffline() {
  try {
    return self.navigator && self.navigator.onLine === false;
  } catch (_) {
    return false;
  }
}

function offlineJsonResponse(message) {
  return new Response(JSON.stringify({ error: message }), {
    status: 503,
    headers: { 'Content-Type': 'application/json; charset=utf-8' }
  });
}

function withTimeout(promise, ms) {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('sw-timeout')), ms);
    promise.then(
      (value) => {
        clearTimeout(timer);
        resolve(value);
      },
      (err) => {
        clearTimeout(timer);
        reject(err);
      }
    );
  });
}

function isCacheableApi(response, pathname) {
  if (!response || !response.ok) return false;
  if (API_NO_CACHE.has(pathname)) return false;
  const cc = response.headers.get('cache-control') || '';
  if (cc.includes('no-store')) return false;
  const ct = response.headers.get('content-type') || '';
  return ct.includes('application/json');
}

async function cacheApiResponse(request, response) {
  try {
    const cache = await caches.open(DATA_CACHE);
    await cache.put(request, response);
    await pruneCache(cache, MAX_DATA_ENTRIES);
  } catch (_) {
    /* 写入失败不影响已返回的响应 */
  }
}

async function fetchAndCacheApi(request, pathname) {
  const response = await fetch(request);
  if (isCacheableApi(response, pathname)) {
    // 必须在 await 之前同步 clone，避免响应体被消费
    const copy = response.clone();
    cacheApiResponse(request, copy);
  }
  return response;
}

async function serveApi(request, url) {
  const cached = await caches.match(request, { cacheName: DATA_CACHE });
  if (cached) {
    if (isSwOffline()) return cached;
    // 在线：网络最多等 API_CACHE_TIMEOUT_MS，超时/失败即返回缓存；后台网络继续更新缓存
    const network = fetchAndCacheApi(request, url.pathname);
    try {
      return await withTimeout(network, API_CACHE_TIMEOUT_MS);
    } catch (_) {
      return cached;
    }
  }
  if (isSwOffline()) {
    return offlineJsonResponse('当前处于离线状态，且没有可用的缓存数据');
  }
  try {
    const network = fetchAndCacheApi(request, url.pathname);
    const response = await withTimeout(network, API_OFFLINE_TIMEOUT_MS);
    return response;
  } catch (_) {
    return offlineJsonResponse('无法连接服务器，且没有可用的缓存数据');
  }
}

async function serveNavigation(request) {
  const cached = await caches.match('/', { cacheName: STATIC_CACHE });
  if (cached) return cached;
  try {
    const response = await fetch(request);
    if (response && response.ok) {
      const copy = response.clone();
      caches
        .open(STATIC_CACHE)
        .then((cache) => cache.put('/', copy))
        .catch(() => {});
    }
    return response;
  } catch (_) {
    return Response.error();
  }
}

function shouldRuntimeCacheStatic(url) {
  return (
    url.pathname.startsWith('/_app/') ||
    url.pathname.startsWith('/icons/') ||
    url.pathname === '/favicon.svg' ||
    url.pathname === '/favicon.png' ||
    url.pathname === '/favicon.ico' ||
    url.pathname === '/manifest.webmanifest' ||
    url.pathname === '/apple-touch-icon.png'
  );
}

async function serveStatic(request, url) {
  const cached = await caches.match(request, { cacheName: STATIC_CACHE });
  if (cached) return cached;
  try {
    const response = await fetch(request);
    if (response && response.ok && shouldRuntimeCacheStatic(url)) {
      const copy = response.clone();
      caches
        .open(STATIC_CACHE)
        .then((cache) => cache.put(request, copy))
        .catch(() => {});
    }
    return response;
  } catch (_) {
    return Response.error();
  }
}

// 封面图的 cache-first 策略：命中即返回并后台刷新；未命中则走网络，失败回退缓存或报错响应。
async function serveCover(request) {
  const cache = await caches.open(COVERS_CACHE);
  const cached = await cache.match(request);
  if (cached) {
    if (!isSwOffline()) {
      // 后台静默刷新，不阻塞当前响应
      fetch(request)
        .then(async (resp) => {
          if (resp && resp.ok) {
            await cache.put(request, resp.clone());
            await pruneCache(cache, MAX_COVERS_ENTRIES);
          }
        })
        .catch(() => {});
    }
    return cached;
  }
  if (isSwOffline()) return Response.error();
  try {
    const response = await fetch(request);
    if (response.ok) {
      try {
        await cache.put(request, response.clone());
        await pruneCache(cache, MAX_COVERS_ENTRIES);
      } catch (_) {
        /* 配额等写入失败不影响本次返回 */
      }
    }
    return response;
  } catch (_) {
    return cached || Response.error();
  }
}

self.addEventListener('push', (event) => {
  if (!event.data) return;

  const data = event.data.json();
  const title = data.title || '幕间提醒';
  const options = {
    body: data.body || '',
    icon: '/icons/icon-192.png',
    badge: '/icons/icon-192.png',
    vibrate: [200, 100, 200],
    tag: data.tag || 'mujian-notification',
    data: data.url || '/',
    requireInteraction: true
  };

  event.waitUntil(self.registration.showNotification(title, options));
});

self.addEventListener('notificationclick', (event) => {
  event.notification.close();

  const url = event.notification.data || '/';

  event.waitUntil(
    clients.matchAll({ type: 'window', includeUncontrolled: true }).then((clientList) => {
      for (const client of clientList) {
        if (client.url.includes(self.location.origin) && 'focus' in client) {
          client.navigate(url);
          return client.focus();
        }
      }
      return clients.openWindow(url);
    })
  );
});

self.addEventListener('message', (event) => {
  const data = event.data;
  if (!data) return;
  if (data.type === 'SKIP_WAITING') {
    self.skipWaiting();
    return;
  }
  if (data.type === 'SET_AUTH_TOKEN') {
    const next = typeof data.token === 'string' ? data.token : '';
    const changed = !tokenSynced || next !== authToken;
    authToken = next;
    tokenSynced = true;
    if (changed) {
      event.waitUntil(
        warmApiCache(authToken)
          .then(() => prefetchCovers())
          .catch(() => {})
      );
    }
  }
});
