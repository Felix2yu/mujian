// 幕间（mujian）服务端入口。
//
// 用法：
//
//	mujian                       # HTTP 服务（API + MCP + CalDAV + 前端静态资源）
//	mujian backup                # 向 stdout 导出 SQLite 一致性快照（供外部备份工具经 docker exec 调用）
//	mujian backup --format zip   # 快照 + data.json + uploads 封面文件，打成 zip 写到 stdout
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	mujianmcp "mujian/internal/mcp"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mujian/internal/backup"
	"mujian/internal/caldav"
	"mujian/internal/config"
	"mujian/internal/db"
	"mujian/internal/handlers"
	"mujian/internal/holiday"
	"mujian/internal/metrics"
	"mujian/internal/storage"
	"mujian/internal/web"

	emcaldav "github.com/emersion/go-webdav/caldav"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// fatal logs a fatal error via slog and exits, replacing log.Fatalf so the
// whole binary uses one structured logger.
func fatal(format string, args ...any) {
	slog.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}

// runGuarded 执行后台任务并吞掉 panic：这些 goroutine 与 HTTP 服务同进程，
// 一次 panic 会把整个服务带走；吞掉后定时任务还能继续跑下一轮。
func runGuarded(name string, f func()) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("background task panicked", "task", name, "panic", p)
		}
	}()
	f()
}

func init() {
	// chi's methodMap only knows the standard HTTP methods and answers 405
	// for anything else. WebDAV methods must be registered BEFORE any routes
	// are added: Handle/Mount with the all-methods mask snapshot the map, so
	// registering early is what lets PROPFIND/REPORT reach the CalDAV handler.
	for _, m := range []string{
		"PROPFIND", "PROPPATCH", "MKCOL", "MKCALENDAR", "COPY", "MOVE",
		"LOCK", "UNLOCK", "REPORT",
	} {
		chi.RegisterMethod(m)
	}
}

// slogLogger is a structured replacement for middleware.Logger. It skips the
// high-frequency low-value paths (health checks, hashed static assets,
// uploaded covers) that dominated the log volume, and keeps everything else
// at Info with a duration field for latency eyeballing.
func slogLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		p := r.URL.Path
		if p == "/healthz" || strings.HasPrefix(p, "/uploads/") || strings.HasPrefix(p, "/_app/") {
			return
		}
		slog.Info("http",
			"method", r.Method, "path", p,
			"status", ww.Status(), "ms", time.Since(start).Milliseconds(),
			"bytes", ww.BytesWritten())
	})
}

// rootFileSystem adapts an *os.Root to http.FileSystem so uploaded files are
// served strictly from within the uploads directory. os.Root (Go 1.24) rejects
// any path escaping the subtree (including ".."), hardening against directory
// traversal at the filesystem layer.
type rootFileSystem struct{ root *os.Root }

func (r rootFileSystem) Open(name string) (http.File, error) {
	// http.FileServer passes a leading-slash path (e.g. "/covers/x.jpg").
	// os.Root.Open treats a leading slash as an absolute path and rejects it
	// ("path escapes from parent"), which surfaces as a 500 for every upload.
	// Strip the leading slash so the path resolves relative to the root;
	// os.Root still rejects ".." segments, keeping traversal protection.
	return r.root.Open(strings.TrimPrefix(name, "/"))
}

// compressibleTypes is chi's default list plus text/calendar. Passing types
// to NewCompressor replaces the default list, so this must stay a superset.
var compressibleTypes = []string{
	"text/html",
	"text/css",
	"text/plain",
	"text/javascript",
	"text/markdown",
	"text/csv",
	"text/vtt",
	"text/calendar",
	"application/javascript",
	"application/x-javascript",
	"application/json",
	"application/atom+xml",
	"application/rss+xml",
	"application/xml",
	"text/xml",
	"image/svg+xml",
}

// authMiddleware enforces the optional bearer token (MUJIAN_AUTH_TOKEN env or
// settings.json "auth_token") on /api and /mcp. When no token is configured it
// is a pass-through, preserving the intranet deployment mode. Exemptions:
//   - GET /api/settings: the SPA fetches display settings (masked secrets)
//     before it can know whether a token is required; mutations stay locked.
//   - POST /api/metrics/client: fire-and-forget beacon that cannot set headers.
//
// The token is accepted via Authorization: Bearer, X-Auth-Token, or a ?token=
// query parameter (so calendar clients can subscribe to /api/calendar.ics).
func authMiddleware(cfg *config.Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := cfg.AuthTokenValue()
			if token == "" ||
				(r.URL.Path == "/api/settings" && r.Method == http.MethodGet) ||
				r.URL.Path == "/api/metrics/client" {
				next.ServeHTTP(w, r)
				return
			}
			provided := ""
			if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
				provided = strings.TrimPrefix(h, "Bearer ")
			}
			if provided == "" {
				provided = r.Header.Get("X-Auth-Token")
			}
			if provided == "" {
				provided = r.URL.Query().Get("token")
			}
			if subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1 {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="mujian"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":"unauthorized"}`))
		})
	}
}

// caldavAuthMiddleware guards the CalDAV endpoints. Apple Calendar authenticates
// with HTTP Basic (the account form has no custom-header option), so the shared
// token is accepted as the Basic password (username is ignored) — in addition to
// the same Bearer / X-Auth-Token / ?token= forms the /api middleware accepts.
// The 401 challenge advertises Basic so first-contact discovery works.
func caldavAuthMiddleware(cfg *config.Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := cfg.AuthTokenValue()
			if token == "" {
				next.ServeHTTP(w, r)
				return
			}
			provided := ""
			if user, pass, ok := r.BasicAuth(); ok {
				provided = pass
				_ = user
			}
			if provided == "" {
				if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
					provided = strings.TrimPrefix(h, "Bearer ")
				}
			}
			if provided == "" {
				provided = r.Header.Get("X-Auth-Token")
			}
			if provided == "" {
				provided = r.URL.Query().Get("token")
			}
			if subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1 {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("WWW-Authenticate", `Basic realm="mujian"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		})
	}
}

// caldavAllow is advertised in response to OPTIONS / 405 so DAV clients learn
// the method set without probing (RFC 7231 Allow header).
const caldavAllow = "OPTIONS, GET, HEAD, PUT, DELETE, PROPFIND, PROPPATCH, REPORT"

// caldavCapabilityMiddleware advertises DAV capabilities on every CalDAV
// response — including the 401 challenges emitted by the auth middleware.
// Apple's CalendarAgent probes OPTIONS during account setup and requires the
// "calendar-access" compliance class (RFC 4791 §5.2.1); go-webdav only emits
// it from inside the handler, which auth would otherwise shield. OPTIONS is
// answered directly (it leaks nothing) so first-contact discovery works.
//
// go-webdav's caldav.backend returns 501 (Not Implemented) for PROPPATCH,
// COPY and MOVE. Apple Calendar surfaces 501 as a visible "update failed"
// exclamation mark or "位置不支持此请求" error. All write/lock methods are
// intercepted here and answered appropriately for a read-only backend.
func caldavCapabilityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Dav", "1, 3, calendar-access, sync-collection")
		if r.Method == http.MethodOptions {
			w.Header().Set("Allow", caldavAllow)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		switch r.Method {
		case "PROPPATCH":
			handlePropPatch(w, r)
		case "COPY", "MOVE", "MKCOL", "MKCALENDAR", "LOCK", "UNLOCK":
			// Collections are fixed and locking is unsupported: refuse with
			// 403 (rather than go-webdav's 501 or chi's bare 405) and repeat
			// the allowed methods so clients settle for read-only access.
			w.Header().Set("Allow", caldavAllow)
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte("read-only CalDAV backend"))
		case http.MethodPost:
			// Only CalDAV scheduling (iTIP) traffic POSTs to these resources;
			// the backend publishes no schedule-inbox/outbox and accepts no
			// scheduling. A clean 405 + Allow (instead of go-webdav's bare
			// 405) lets CalendarAgent retire the operation without a badge.
			w.Header().Set("Allow", caldavAllow)
			w.WriteHeader(http.StatusMethodNotAllowed)
			w.Write([]byte("CalDAV scheduling POST is not supported"))
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// handlePropPatch parses a PROPPATCH request body, collects the property names,
// and returns a 207 Multi-Status with 200 OK for each. This is a no-op for our
// read-only backend: the response tells the client the properties were accepted,
// but we never persist them — the next sync re-serves canonical data.
func handlePropPatch(w http.ResponseWriter, r *http.Request) {
	type propUpdate struct {
		XMLName xml.Name `xml:"DAV: propertyupdate"`
		Set     []struct {
			Prop struct {
				Any []xml.Name `xml:",any"`
			} `xml:"prop"`
		} `xml:"set"`
		Remove []struct {
			Prop struct {
				Any []xml.Name `xml:",any"`
			} `xml:"prop"`
		} `xml:"remove"`
	}

	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}

	var update propUpdate
	names := make([]xml.Name, 0)
	if len(body) > 0 {
		if err := xml.Unmarshal(body, &update); err == nil {
			for _, s := range update.Set {
				names = append(names, s.Prop.Any...)
			}
			for _, rm := range update.Remove {
				names = append(names, rm.Prop.Any...)
			}
		}
	}

	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
	buf.WriteString(`<D:multistatus xmlns:D="DAV:"><D:response><D:href>`)
	_ = xml.EscapeText(&buf, []byte(r.URL.Path))
	buf.WriteString(`</D:href><D:propstat><D:prop>`)
	for _, n := range names {
		buf.WriteString(`<D:`)
		_ = xml.EscapeText(&buf, []byte(n.Local))
		buf.WriteString(`/>`)
	}
	buf.WriteString(`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	w.Write(buf.Bytes())
}

// caldavWellKnown redirects RFC 6764 discovery requests to the principal URL.
// go-webdav's own well-known handling answers with 308, which some Apple
// releases do not follow during account setup; 302 is universally supported.
func caldavWellKnown(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/caldav/user/", http.StatusFound)
}

// caldavSiteDiscovery makes the host root itself a valid CalDAV discovery
// endpoint. CalendarAgent periodically re-validates the account against the
// bare URL the user entered (https://host) and even guessed principal paths
// (e.g. /principals/); previously only GET was routed there, so PROPFIND /
// OPTIONS received a bare 405 and Calendar.app showed "位置不支持此请求".
// OPTIONS answers with the DAV compliance classes; every other WebDAV method
// is redirected to the principal URL, exactly like /.well-known/caldav.
func caldavSiteDiscovery(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Dav", "1, 3, calendar-access")
	if r.Method == http.MethodOptions {
		w.Header().Set("Allow", caldavAllow)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/caldav/user/", http.StatusFound)
}

func main() {
	// 外部备份工具（docker-db-auto-backup）经 docker exec 调用 `mujian backup`，
	// 把一致性快照写到 stdout。必须拦在最前面——早于服务路径的 flag 解析、存储初始化、
	// 迁移、种子、后台任务与 HTTP 服务：导出进程只做导出这一件事（config.Load 只读
	// 环境变量，没有副作用，导出与主进程因此共用同一套 DB_PATH / UPLOAD_DIR 解析）。
	// stdout 只承载产物字节，日志一律走 stderr（slog 默认输出即 stderr）。
	if len(os.Args) > 1 && os.Args[1] == "backup" {
		if err := runBackup(os.Args[2:], os.Stdout); err != nil {
			slog.Error("备份导出失败", "err", err)
			os.Exit(1)
		}
		return
	}

	cfg := config.Load()

	database, err := db.New(cfg.DBPath)
	if err != nil {
		fatal("failed to init db: %v", err)
	}
	defer database.Close()
	database.SetLocation(cfg.Location())

	if err := cfg.LoadFromFile(filepath.Join(filepath.Dir(cfg.DBPath), "settings.json")); err != nil {
		fatal("failed to load settings.json: %v", err)
	}

	// 存储后端按当前配置动态解析：设置页切换 本地↔S3 或改凭据即时生效，
	// 无需重启（storage.New 仅保留给测试使用）。
	st := storage.NewDynamic(cfg)

	// Aggregate the database connection-pool stats into /metrics on scrape
	// (never on the request hot path).
	metricsM := metrics.New()
	metricsM.Extra = func() map[string]any {
		s := database.SQLStats()
		return map[string]any{
			"mujian_db_connections_open":      s.OpenConnections,
			"mujian_db_connections_in_use":    s.InUse,
			"mujian_db_connections_idle":      s.Idle,
			"mujian_db_wait_count_total":      s.WaitCount,
			"mujian_db_wait_duration_seconds": s.WaitDuration.Seconds(),
		}
	}

	r := chi.NewRouter()
	r.Use(metricsM.Middleware) // outermost: measures the full handling time
	r.Use(slogLogger)
	r.Use(middleware.Recoverer)
	// Compression level 1 instead of 5: on the low-power production CPU the
	// level-5 CPU cost outweighed the bandwidth saving for large JSON
	// responses (measured: +75% latency on a 720KB payload), while level 1
	// keeps ~95% of the size reduction. text/calendar is added to the
	// compressible types so the 400KB+ ICS feed stops being shipped raw.
	// NOTE: passing types here REPLACES chi's default list, so the defaults
	// are spelled out again.
	r.Use(middleware.NewCompressor(1, compressibleTypes...).Handler)

	registerPprof(r)

	// Lightweight instrumentation endpoints. /metrics is scrape-friendly
	// (JSON by default, Prometheus text with ?format=prometheus); the client
	// vitals beacon is a fire-and-forget POST from the SPA.
	r.Get("/metrics", metricsM.Handler())
	r.Post("/api/metrics/client", metricsM.ClientVitalsHandler())

	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := database.Ping(); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte("db unhealthy"))
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})

	// 自动备份：快照写在数据库同目录的 backups/ 下；settings.json 先于
	// Start() 加载，启动即按已保存的间隔调度。
	backupMgr := backup.New(database, filepath.Join(filepath.Dir(cfg.DBPath), "backups"), cfg)
	// 备份「上传 S3」：BackupRemote 开启时把快照推送到桶内 backups/ 目录。
	// 每次调用按最新 config 重建 S3 客户端，保证设置页改凭据即时生效。
	backupMgr.SetRemotePusher(func(key string, data []byte) error {
		s3cfg := cfg.GetS3Settings()
		if s3cfg.Bucket == "" || s3cfg.AccessKey == "" {
			return fmt.Errorf("S3 未配置完整（需要 Bucket 与 Access Key）")
		}
		s := storage.NewS3StorageFromSettings(s3cfg, cfg.GetImageFormat)
		return s.PutRaw(key, data)
	})
	backupMgr.SetRemoteDeleter(func(key string) error {
		s3cfg := cfg.GetS3Settings()
		if s3cfg.Bucket == "" || s3cfg.AccessKey == "" {
			return nil // 没配 S3：远端本来就没有副本，按“已删除”处理
		}
		s := storage.NewS3StorageFromSettings(s3cfg, cfg.GetImageFormat)
		return s.DeleteRaw(key)
	})
	backupMgr.Start()
	defer backupMgr.Stop()

	// 回收站自动清理：启动时 + 每 24 小时清掉 30 天前的软删除记录。
	go func() {
		purge := func() {
			if n, err := database.PurgeExpiredDeletedRecords(30 * 24 * time.Hour); err != nil {
				slog.Warn("purge expired trash", "err", err)
			} else if n > 0 {
				slog.Info("purged expired trash", "records", n)
			}
			// Trim the CalDAV sync journal to the retained window so stale
			// tokens (which trigger an automatic client resync) stay bounded.
			if n, err := database.PruneCaldavChangelogDefault(); err != nil {
				slog.Warn("prune caldav changelog", "err", err)
			} else if n > 0 {
				slog.Info("pruned caldav changelog", "rows", n)
			}
		}
		runGuarded("purge-expired-trash", purge)
		t := time.NewTicker(24 * time.Hour)
		defer t.Stop()
		for range t.C {
			runGuarded("purge-expired-trash", purge)
		}
	}()

	h := handlers.New(database, cfg, st, backupMgr)
	r.Mount("/api", authMiddleware(cfg)(h.Routes()))

	// 中国节假日：启动时先写入内置数据（离线可用），再异步尝试外部刷新；
	// 刷新成功与否都不阻塞启动，失败静默保留已有数据（Refresh 内部按
	// 12 小时节流，跨重启生效）。
	go func() {
		refresh := func() {
			runGuarded("holiday-seed", func() { holiday.Seed(database) })
			if err := holiday.Refresh(context.Background(), database); err != nil {
				slog.Debug("refresh holidays", "err", err)
			}
		}
		runGuarded("refresh-holidays", refresh)
		t := time.NewTicker(12 * time.Hour)
		defer t.Stop()
		for range t.C {
			runGuarded("refresh-holidays", refresh)
		}
	}()

	// MCP over Streamable HTTP：与 /api 同进程同库，供 AI 客户端远程调用
	// （默认无鉴权，暴露面与 /api 一致，由反向代理/内网边界保护；配置
	// MUJIAN_AUTH_TOKEN 后与 /api 一样要求 Bearer token）。
	r.Mount("/mcp", authMiddleware(cfg)(mujianmcp.New(database, backupMgr).HTTPHandler()))

	// CalDAV（只读）：让 iOS/macOS 原生日历以账户方式同步演出事件。CalDAV
	// 同步进来的事件在本机地理编码，LOCATION 可出地图卡片——这是 ICS 订阅
	// （Apple 对订阅源不渲染地图）做不到的。写操作在 backend 层一律 403。
	// 能力头中间件在最外层（OPTIONS 直答、DAV 头对 401 也可见），其内是
	// Basic/Bearer 鉴权，最内是 go-webdav 协议栈。
	caldavBackend := caldav.New(database, cfg)
	caldavHandler := &emcaldav.Handler{Backend: caldavBackend, Prefix: "/caldav"}
	// Stack (outer→inner): capability/OPTIONS → Basic/Bearer auth →
	// RFC 6578 sync-collection (REPORT + PROPFIND token injection) →
	// go-webdav protocol handler.
	caldavStack := caldavCapabilityMiddleware(
		caldavAuthMiddleware(cfg)(caldav.NewSyncMiddleware(caldavBackend, caldavHandler)),
	)
	r.Mount("/caldav", caldavStack)
	r.Handle("/.well-known/caldav", caldavCapabilityMiddleware(caldavAuthMiddleware(cfg)(http.HandlerFunc(caldavWellKnown))))

	// Site-wide WebDAV discovery fallback: every path not claimed by a more
	// specific mount (/api, /mcp, /caldav, /uploads) answers DAV discovery and
	// redirects to the principal. This catches the bare host root plus the
	// principal paths CalendarAgent guesses during re-validation, instead of
	// letting chi answer those methods with a bare 405.
	for _, m := range []string{
		http.MethodOptions, "PROPFIND", "REPORT", "PROPPATCH",
		"MKCOL", "MKCALENDAR", "COPY", "MOVE", "LOCK", "UNLOCK",
	} {
		r.Method(m, "/*", http.HandlerFunc(caldavSiteDiscovery))
	}

	// Serve uploaded covers from the uploads dir, but constrain file access to
	// that subtree using os.Root (Go 1.24) so path traversal outside the dir
	// is rejected at the filesystem layer rather than relying on string
	// cleaning alone. Falls back to http.Dir when local storage is disabled.
	var uploadFS http.FileSystem = http.Dir(cfg.UploadDir)
	if cfg.AllowLocalStorage {
		if root, rerr := os.OpenRoot(cfg.UploadDir); rerr == nil {
			uploadFS = rootFileSystem{root}
		} else {
			slog.Warn("could not open upload dir root; serving via http.Dir fallback", "dir", cfg.UploadDir, "err", rerr)
		}
	}
	uploadCache := http.StripPrefix("/uploads/", http.FileServer(uploadFS))
	r.Handle("/uploads/*", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=2592000, immutable")
		uploadCache.ServeHTTP(w, r)
	}))

	if !web.HasBuild() {
		fatal("frontend dist is empty: build the frontend (web/dist) and re-copy it to internal/web/dist before compiling")
	}
	sub := web.FS()

	fileServer := http.FileServer(http.FS(sub))
	r.Get("/*", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if p, ok := strings.CutPrefix(path, "/"); ok {
			path = p
		}
		if path == "" {
			path = "index.html"
		}

		f, err := sub.Open(path)
		if err != nil {
			r.URL.Path = "/"
			fileServer.ServeHTTP(w, r)
			return
		}
		f.Close()

		// SvelteKit emits content-hashed assets under /_app/immutable; those
		// are safe to cache forever. Everything else (the HTML shell, entry
		// chunks) must be revalidated on every load so a redeploy reaches the
		// browser immediately instead of serving a stale cached page whose
		// referenced chunks no longer exist.
		if strings.HasPrefix(path, "_app/immutable/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		// Go 的标准库不认识 .webmanifest，会嗅探成 text/plain。装应用照样能过，
		// 但浏览器会记一条「MIME 不合规」的告警；显式声明即可消除。
		if path == "manifest.webmanifest" {
			w.Header().Set("Content-Type", "application/manifest+json")
		}
		// sw.js 与 manifest 必须能被立刻拿到：被缓存住的话浏览器会一直用旧 SW
		// 接管页面，「有新版本」的提示也就永远等不来。
		if path == "sw.js" || path == "manifest.webmanifest" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		fileServer.ServeHTTP(w, r)
	})

	addr := "0.0.0.0:" + cfg.Port
	slog.Info("mujian server starting", "addr", addr)

	// Explicit server with header/idle timeouts instead of the zero-value
	// http.ListenAndServe defaults, which let slow clients hold connections
	// indefinitely. ReadTimeout and WriteTimeout stay at 0 on purpose: the
	// NDJSON streaming handlers (/api/covers/thumbs, /api/covers/convert-batch)
	// legitimately run for minutes and a WriteTimeout would cut them off.
	// For an intranet, single-user deployment behind Nginx, header+idle
	// timeouts are the right trade-off.
	srv := &http.Server{
		Addr:              addr,
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	if err := srv.ListenAndServe(); err != nil {
		fatal("server error: %v", err)
	}
}
