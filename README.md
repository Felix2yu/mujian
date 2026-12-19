# 幕间 (MuJian)

![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white) ![Svelte](https://img.shields.io/badge/Svelte-5-FF3E00?logo=svelte&logoColor=white) [![build](https://img.shields.io/github/actions/workflow/status/Felix2yu/mujian/build.yml?branch=main)](https://github.com/Felix2yu/mujian/actions) [![codecov](https://codecov.io/gh/Felix2yu/mujian/branch/main/graph/badge.svg)](https://codecov.io/gh/Felix2yu/mujian) [![last-commit](https://img.shields.io/github/last-commit/Felix2yu/mujian)](https://github.com/Felix2yu/mujian) [![license](https://img.shields.io/github/license/Felix2yu/mujian)](https://github.com/Felix2yu/mujian/blob/main/LICENSE)

现场演出记录管理应用。记录每一场演出，管理剧目与折子档案，支持日历、地图、数据分析、封面管理与 PWA 离线使用。

## 功能特性

- **演出记录** — 添加/编辑/删除演出（删除进回收站，保留 30 天可恢复），批量更新与删除，搜索与多条件筛选；关键词搜索支持空格分隔多词（AND 组合，如「牡丹亭 上海」）
- **复制新建** — 新建演出时可搜索既往演出，勾选需要的字段一键复制（内容类字段默认勾选，时间/封面/状态/评分/座位/同行默认不勾）
- **时间冲突提醒** — 新建/编辑演出填写时间后，自动检测与既有演出的时段重叠（开场+时长区间），列出撞车场次提示购票时间冲突；仅提醒，不阻止保存
- **剧目与折子** — 剧目（剧种）档案、折子别名、手动排序；演出自动关联剧目
- **日历视图** — 按月查看演出，支持海报显示；显示中国法定节假日与调休补班（休/班角标 + 节日名，内置数据离线可用、定期自动刷新）；ICS 订阅 / 导出，以及只读 CalDAV 服务端（iOS/macOS 原生日历，LOCATION 显示地图卡片），详见 [docs/calendar.md](docs/calendar.md)
- **数据分析** — 统计总览、月度趋势、分类/城市分布、消费统计、高分推荐
- **地图** — Leaflet 地图按城市/场馆查看演出，同场馆坐标自动对齐
- **封面管理** — 内容哈希去重合并、未引用封面清理与回收站、统一缩略图、批量格式转换（AVIF / WebP / JPEG）
- **自动备份** — 设置页可配格式（数据库快照 / data.json / zip 含封面）、间隔与保留份数，定时快照到 `data/backups/`，支持手动备份、下载、在线恢复与推送 S3
- **票根多图** — 每场演出可附加多张照片（票根/现场照），详情页相册浏览与管理
- **存储热切换** — 本地 ↔ S3 保存后立即生效，无需重启
- **导入导出** — 兼容「记录现场」导出的 `data.json` 与 `JI_LU_XIAN_CHANG.android.zip`（含 base64 封面），支持 JSON / ZIP 备份恢复
- **AI 助手（MCP）** — 内置 Model Context Protocol 服务器，支持 AI 批量查询/修改/分析演出数据：按演员统一剧团、合并近似场馆写法、从互联网补充剧目常演折子等
- **货殖账单关联** — 与自建记账系统「货殖」打通，演出可绑定账单 ID，详情页展示「门票实付 / 其他开销」分项与合计，优先采用货殖金额而非内建费用，详见 [docs/huozhi.md](docs/huozhi.md)
- **PWA 支持** — 可添加到主屏幕，离线缓存，推送通知提醒
- **暗色模式** — 跟随系统或手动切换

## 技术栈

| 层级 | 技术 |
|------|------|
| 前端 | SvelteKit, Svelte 5, pnpm, Vite, Leaflet |
| 后端 | Go 1.27, Chi Router, log/slog, PGO |
| 数据库 | SQLite（modernc.org/sqlite，纯 Go） |
| 图片 | AVIF（默认）/ WebP / JPEG（avif-go、chai2010/webp 自带静态库，需 CGO） |
| 存储 | 本地磁盘或 S3（AWS SDK v2），封面按内容哈希（`covers/<sha256>.<ext>`）寻址 |
| 部署 | Docker（ghcr.io/felix2yu/mujian，amd64/arm64），docker-compose |
| CI/CD | GitHub Actions + Codecov（覆盖率 ≥85% 门禁） |

## 快速开始

### 环境要求

- Node.js 20+ 与 pnpm
- Go 1.27
- CGO 编译器（AVIF/WebP 编码需要；两个图像库自带静态库，无需系统 libavif）：
  - macOS：Xcode Command Line Tools
  - Debian/Ubuntu：`apt install gcc`

### 开发模式

```bash
# 前端（端口 5173，API 自动代理到 :8080）
cd web && pnpm install
pnpm run dev

# 后端（端口 8080，dev.sh 监听 .go 变化自动重建重启）
cd .. && make dev-backend
```

访问 http://localhost:5173 。

### 生产构建

```bash
make build
```

产物为 `bin/mujian`（前端 dist 已内嵌），运行：

```bash
./bin/mujian
```

配置通过环境变量，见下文「环境变量」。

### Docker

```bash
make docker   # docker compose up -d
```

镜像构建于 GitHub Actions（`ghcr.io/felix2yu/mujian`），`docker-compose.yml` 挂载 `mujian-data` 卷，默认端口 8080。

### 测试与覆盖率

```bash
CGO_ENABLED=1 go test ./... -coverprofile=coverage.out
```

CI 中每次推送/PR 都会运行测试并上传 Codecov；`codecov.yml` 设定 project 与 patch 覆盖率目标 **85%**（`main.go` 与 pprof 调试桩不计入门禁）。

## AI 助手（MCP 服务）

后端内置 MCP（Model Context Protocol）服务器，随 HTTP 服务启动并通过 `/mcp` 端点以 Streamable HTTP 暴露，直接读写数据库，供 opencode 等 AI 编程助手批量查找、修改、分析演出数据。

```bash
./bin/mujian        # MCP 随服务自动启动；opencode 用户由项目根 opencode.json 接管（remote 指向 /mcp）
```

工具共 8 类 34 个，覆盖查询分析、CRUD、批量修改、剧目/折子/演员/分类/封面管理。详细清单见 [docs/mcp.md](docs/mcp.md)。

典型场景：

1. **按演员统一剧团** — 预览某演员全部演出的剧团写法，一次统一为标准名。
2. **合并近似场馆** — 如「xx剧院」与「xx剧院（某某店）」实为同址，合并地址并同步坐标。
3. **补充剧目常演折子** — AI 联网查证后批量写入剧目折子档案，供演出记录选用。
4. **发现并清理重复封面** — 按内容哈希查重，合并引用后清理孤立文件。

所有修改类工具均支持 `dry_run` 预览（默认 `true`）。配置 `MUJIAN_AUTH_TOKEN` 后，MCP 客户端需在请求头携带 `Authorization: Bearer <令牌>`。详细说明见 [AGENTS.md](AGENTS.md) 与 [docs/mcp.md](docs/mcp.md)。

## 环境变量

> 环境变量统一使用 `MUJIAN_` 前缀；无前缀旧名称（`PORT`、`DB_PATH`、`HUOZHI_ENABLED` 等）与历史 `MJ_AUTH_TOKEN` 仍作为兼容回退读取，新部署请使用新名称。`TZ`、`PUID`、`PGID` 为容器级变量，保持原名。

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `MUJIAN_PORT` | `8080` | HTTP 监听端口 |
| `MUJIAN_DB_PATH` | `./data/mujian.db` | SQLite 数据库路径（WAL 模式 + `synchronous=NORMAL`，导入走单事务批量写入） |
| `MUJIAN_UPLOAD_DIR` | `./data/uploads` | 封面/缩略图存储目录 |
| `MUJIAN_TZ`（回退 `TZ`） | `Asia/Shanghai` | 时区 |
| `MUJIAN_IMAGE_FORMAT` | `avif` | 新上传封面编码格式（`avif`/`webp`/`jpeg`），可在设置页改，立即生效 |
| `MUJIAN_STORAGE_TYPE` | `local` | `local` 或 `s3`（设置页可切换） |
| `MUJIAN_ALLOW_LOCAL_STORAGE` | `true` | 设为 `false` 时禁用本地存储选项 |
| `MUJIAN_THEME` | `auto` | 默认主题（`auto`/`light`/`dark`） |
| `MUJIAN_S3_ENDPOINT` / `MUJIAN_S3_BUCKET` / `MUJIAN_S3_REGION` | — | S3 对象存储配置（使用 S3 时必填） |
| `MUJIAN_S3_ACCESS_KEY` / `MUJIAN_S3_SECRET_KEY` | — | S3 凭证 |
| `MUJIAN_S3_PUBLIC_URL` | — | S3 封面公开访问地址前缀 |
| `MUJIAN_AUTH_TOKEN`（回退 `MJ_AUTH_TOKEN`） | — | 设置后所有 API/MCP 请求需携带该令牌（Bearer 头或 `?token=` 参数） |
| `MUJIAN_HUOZHI_ENABLED` | `false` | 货殖账单关联总开关 |
| `MUJIAN_HUOZHI_DOMAIN` | — | 货殖实例域名 |
| `MUJIAN_HUOZHI_API_KEY` | — | 货殖 API Key（`X-API-Key`） |
| `MUJIAN_HUOZHI_BILL_PATH` | `/bills/{id}` | 账单页路径模板（`{id}` 替换为账单 ID） |
| `MUJIAN_HUOZHI_TICKET_CATEGORIES` | `娱乐,演出,门票,戏,剧,综艺,电影,演唱会,音乐会,话剧,曲艺,相声` | 命中即归「门票实付」的分类关键词（逗号分隔） |
| `MUJIAN_BACKUP_INTERVAL_HOURS` | `0` | 自动备份间隔（0 = 关闭），可在设置页改 |
| `MUJIAN_BACKUP_KEEP` | `10` | 备份快照保留份数 |
| `MUJIAN_BACKUP_FORMAT` | `db` | 备份格式（`db`/`json`/`zip`） |
| `MUJIAN_BACKUP_REMOTE` | `false` | 备份成功后推送到 S3 的 `backups/` 目录 |

## 项目结构

```
mujian/
├── cmd/mujian/                # 入口：flag 解析 / 装配 / 启动
│   ├── main.go                # 路由挂载（/api、/mcp、/caldav）、uploads 静态服务（os.Root 防护）
│   ├── version.go             # -X main.version 注入对象
│   └── default.pgo            # PGO profile
├── internal/                  # Go 私有业务包
│   ├── config/                # 配置加载与设置持久化
│   ├── db/                    # SQLite 数据层
│   ├── handlers/              # HTTP 处理器（含流式进度接口）
│   ├── ics/                   # iCalendar 导出
│   ├── caldav/                # 只读 CalDAV 服务端（go-webdav 适配）
│   ├── mcp/                   # MCP 服务器（AI 批量查询/修改/分析工具）
│   ├── models/                # 数据模型
│   ├── storage/               # 封面存储（本地/S3）、图片编解码、格式嗅探
│   └── web/                   # go:embed 内嵌前端产物（embed.go + dist/ 占位）
├── web/                       # SvelteKit 前端
│   ├── src/
│   │   ├── lib/               # 组件 (RecordForm, RecordCard, BatchEditModal...)、api.js、stores.js
│   │   └── routes/            # 页面路由
│   │       ├── +page.svelte           # 首页（演出列表）
│   │       ├── records/               # 演出详情 / 新增 / 编辑
│   │       ├── dramas/                # 剧目与折子
│   │       ├── categories/            # 分类管理
│   │       ├── covers/                # 封面管理（去重/清理/缩略图/格式转换）
│   │       ├── map/                   # 地图
│   │       ├── import/                # 导入
│   │       ├── analytics/             # 数据分析
│   │       └── settings/              # 设置
│   └── static/sw.js           # Service Worker（PWA 缓存与推送）
├── codecov.yml                # Codecov 覆盖率门禁
├── .github/workflows/ci.yml   # CI：构建 + 测试 + 覆盖率上传 + Docker 镜像
├── docker-compose.yml
├── Dockerfile
└── Makefile
```

## API 接口

所有接口前缀 `/api`：

| 方法 | 路径 | 说明 |
|------|------|------|
| GET/POST | `/records` | 列表 / 创建演出 |
| GET/PUT/DELETE | `/records/{id}` | 详情 / 更新 / 删除 |
| GET | `/records/all` `/records/search` | 全量列表 / 搜索 |
| POST | `/records/batch` `/records/batch/delete` | 批量更新 / 批量删除 |
| POST | `/records/align-venues` | 同场馆坐标对齐 |
| GET | `/records/deleted` | 回收站列表 |
| POST | `/records/{id}/restore`、`/records/trash/purge` | 从回收站恢复 / 清空回收站 |
| DELETE | `/records/{id}/purge` | 彻底删除（不可恢复） |
| GET/POST/DELETE | `/records/{id}/photos` | 票根照片列表 / 关联 / 移除（`{pid}` 删除、`/reorder` 排序） |
| POST | `/records/import` | 导入（JSON / 记录现场 ZIP） |
| GET | `/records/conflicts?start=&duration=` | 时间冲突检测：返回与 `[start, start+duration)` 重叠的既有演出（`duration` 为 0 时按默认 120 分钟估算，`exclude=` 排除自身，仅提示不阻止保存） |
| GET/POST | `/categories`；PUT/DELETE `/categories/{id}` | 分类管理 |
| POST | `/categories/reorder` | 分类手动排序（`{"ids":[...]}`） |
| GET/POST | `/dramas` | 剧目列表 / 创建 |
| GET/PUT/DELETE | `/dramas/{id}` | 剧目详情（含折子与关联演出）/ 更新 / 删除 |
| POST | `/dramas/reorder` | 剧目手动排序（`{"ids":[...]}`，首个为最前） |
| POST | `/dramas/{id}/zhezis` | 新建折子 |
| PUT/DELETE | `/zhezis/{id}` | 更新 / 删除折子 |
| POST | `/dramas/{id}/zhezis/reorder` | 折子排序 |
| GET | `/dramas/tree` | 剧目+折子结构（选择器用） |
| GET | `/calendar` `/calendar.ics` | 月历事件 / ICS 导出 |
| GET | `/holidays?year=` | 中国法定节假日与调休补班（日历页 休/班 角标） |
| PROPFIND/REPORT | `/caldav`（`/.well-known/caldav` 自动发现） | 只读 CalDAV 日历（密码=访问令牌），见 [docs/calendar.md](docs/calendar.md) |
| GET | `/stats` `/dashboard` | 统计 / 仪表盘 |
| GET | `/autocomplete/{field}` `/field/{field}/{value}` | 字段补全 / 字段筛选 |
| GET/PUT | `/settings` | 读取 / 更新设置 |
| GET | `/records/{id}/bills` | 解析演出关联的货殖账单（明细 / 分项 / 合计），见 [docs/huozhi.md](docs/huozhi.md) |
| POST | `/huozhi/bills` | 保存前批量预览货殖账单 |
| POST | `/settings/test-huozhi` | 校验货殖配置（可带 `bill_id` 真实拉取一次） |
| POST | `/upload` | 上传封面（≤8MB，按当前编码格式存储） |
| GET | `/export?format=zip` | 导出 JSON / ZIP 备份 |
| POST | `/backup/run`、`/backup/restore-from` | 立即备份 / 从已有快照恢复（json/zip） |
| GET | `/backup/list`、`/backup/download?file=` | 备份列表 / 下载快照 |
| DELETE | `/backup?file=` | 删除一份备份 |
| GET | `/covers` | 封面复用选择器 |
| GET/POST | `/covers/duplicates` `/covers/merge` | 查重 / 合并重复封面 |
| GET/POST | `/covers/orphans` `/covers/cleanup` | 未引用封面扫描 / 清理 |
| POST | `/covers/trash/purge` | 清空回收站 |
| POST | `/covers/thumbs` | 重新生成缩略图 |
| POST | `/covers/convert` | 单张封面格式转换 |
| POST | `/covers/convert-batch` | 批量格式转换（流式进度） |

> 批量转换与缩略图重生成接口以 NDJSON 流式返回进度（每行一个 JSON，`done:true` 结尾），前端展示实时进度；HTTP 层面无固定超时。

## 演出状态

`active_status` 整型字段：

| 值 | 显示 |
|----|------|
| 0 | 正常 |
| 1 | 想看 |
| 2 | 已取消 |
| 3 | 未赴约 |

## 封面与图片

- 封面按内容哈希存储，相同内容自动去重（`covers/<sha256>.<ext>`）；缩略图为独立文件（`covers/<hash>.thumb.<ext>`）。
- 批量格式转换按**真实编码格式（魔数嗅探）**跳过已是目标格式的文件，不会因扩展名误判而重复压缩。
- 「重新生成缩略图」按当前编码设置为所有封面重建缩略图并清理旧格式。

## 数据备份

- **导出**：设置页或 `GET /api/export`（JSON），`?format=zip` 同时打包封面文件。
- **导入**：设置页「恢复备份」，或演出导入页上传 `data.json` / 「记录现场」导出的 `JI_LU_XIAN_CHANG.android.zip`（自动解码 base64 封面）。
- **自动备份**：设置页可配置格式、间隔与保留份数。格式三选一：数据库快照（`.db`，SQLite `VACUUM INTO`，停机换回文件即可恢复）、纯数据（`data.json`）、数据 + 封面（`.zip`，即完整导出包）；后两种可从「数据」页导入恢复。间隔：每天 / 每 3 天 / 每周 / 每 2 周 / 每月 / 每季度，默认关闭。快照类备份只含数据库，封面文件在 `data/uploads/covers/`（S3 模式在桶里）。

### 命令行导出（`mujian backup`）

数据库在应用运行时被外部工具备份，靠的是应用自己产出的事务级一致快照：`mujian backup`
用 SQLite `VACUUM INTO` 把快照写到 **stdout**，日志一律走 stderr，不跑迁移、不写种子、
不建目录（库文件不存在直接报错，绝不产出空库）。[docker-db-auto-backup](https://github.com/Felix2yu/docker-db-auto-backup)
经 `docker exec` 采集这条流，`docker-compose.yml` 里的 `BACKUP_SQLITE_CMD=/app/mujian backup` 就是它。
（命令写绝对路径：镜像把二进制放在 `/app`，而 `/app` 不在容器 PATH 上。）
手工备份是同一条命令：

```bash
# 只有数据库：快照小、几秒完事
docker exec <容器名> /app/mujian backup > mujian-$(date +%F).db

# 数据库 + data.json + 全部封面文件：唯一「完整」的形态
docker exec <容器名> /app/mujian backup --format zip > mujian-$(date +%F).zip
```

两种形态谁算完整要说清楚：

| 形态 | 含什么 | 不含什么 | 恢复方式 |
|------|--------|----------|----------|
| `db`（默认） | SQLite 一致性快照（含 WAL 里已提交的数据） | **封面文件**（`UPLOAD_DIR` 下的 `covers/`、`covers_trash/`） | 停机后把文件放回数据目录（`/app/data/mujian.db`，注意属主）再启动 |
| `zip` | 上面的快照（包内 `mujian.db`）+ `data.json` + `UPLOAD_DIR` 下**每一个文件** | S3 存储模式下的远端封面（本地目录为空时包里没有图） | 冷备：放回 `mujian.db`；或在线：把整包经「恢复备份」导入（走 `data.json` + `covers/`） |

**只有 `--format zip` 是完整备份**，代价是产物体积≈整个媒体库（封面全量，含缩略图与回收站里
尚未清空的图），库大时一次几十上百 MB 起步、耗时也长。`db` 形态则必须自己补上 `data/uploads`
目录（或直接备整个 `mujian-data` 卷）。

接入外部备份工具时：默认扩展名是 `.db`，改成 zip 必须同时声明 `BACKUP_SQLITE_EXT=zip`——
工具按魔数校验产物，用 `db` 的校验去吃一份 zip 会判为坏文件丢弃。工具侧约定见其
[docs/sqlite-backup-design.md](https://github.com/Felix2yu/docker-db-auto-backup/blob/main/docs/sqlite-backup-design.md) §7.2。

## 测试覆盖率

CI 每次推送/PR 自动运行测试并上传 Codecov（目标 ≥85%）。实时覆盖率见下方图表：

[![codecov](https://codecov.io/gh/Felix2yu/mujian/branch/main/graph/badge.svg)](https://codecov.io/gh/Felix2yu/mujian)

<img src="https://codecov.io/gh/Felix2yu/mujian/graphs/icicle.svg" alt="Codecov 覆盖率冰柱图" width="100%">

> 另提供 [sunburst](https://codecov.io/gh/Felix2yu/mujian/graphs/sunburst.svg) 与 [tree](https://codecov.io/gh/Felix2yu/mujian/graphs/tree.svg) 两种视图。

## 许可证

本项目以 [MIT](LICENSE) 发布，© 2026 Felix2yu。
