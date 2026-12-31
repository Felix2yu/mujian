package handlers

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mujian/internal/backup"
	"mujian/internal/config"
	"mujian/internal/db"
	"mujian/internal/ics"
	"mujian/internal/models"
	"mujian/internal/storage"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

type Handler struct {
	db      *db.DB
	cfg     *config.Config
	storage storage.Storage
	backup  *backup.Manager
	// TTL caches for the read-only aggregate endpoints; invalidated by
	// statsInvalidationMiddleware after every successful mutation.
	statsCache     *statsCache[*models.Stats]
	dashboardCache *statsCache[*models.DashboardStats]
	analyticsCache *statsCache[*models.AnalyticsData]
	// per-year cache for the yearly report (single-entry statsCache holding
	// the map lets different years coexist while one invalidate clears all).
	yearlyCache *statsCache[map[int]*models.YearlyReport]
}

func New(database *db.DB, cfg *config.Config, st storage.Storage, bm *backup.Manager) *Handler {
	h := &Handler{
		db:             database,
		cfg:            cfg,
		storage:        st,
		backup:         bm,
		statsCache:     newStatsCache[*models.Stats](5 * time.Second),
		dashboardCache: newStatsCache[*models.DashboardStats](5 * time.Second),
		analyticsCache: newStatsCache[*models.AnalyticsData](5 * time.Second),
		yearlyCache:    newStatsCache[map[int]*models.YearlyReport](5 * time.Second),
	}
	// 自动备份的 JSON/ZIP 两种格式复用导出端点的构建逻辑；数据库快照格式
	// 由 backup.Manager 自己执行 VACUUM INTO，无需导出器。
	if bm != nil {
		bm.SetExporter(h.writeExportJSON, h.writeExportZIP)
	}
	return h
}

// invalidateStats drops all aggregate caches (called after mutations).
func (h *Handler) invalidateStats() {
	h.statsCache.invalidate()
	h.dashboardCache.invalidate()
	h.analyticsCache.invalidate()
	h.yearlyCache.invalidate()
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()

	// Clear the aggregate caches after any successful mutating request.
	r.Use(statsInvalidationMiddleware(h.invalidateStats))
	// Cap request bodies so an unauthenticated client cannot force the server
	// to buffer unbounded JSON. Multipart endpoints get a larger allowance.
	r.Use(bodyLimitMiddleware)

	r.Get("/records", h.listRecords)
	r.Get("/records/all", h.listAllRecords)
	r.Get("/records/search", h.searchRecords)
	// 未来演出精简流：供众妙排提醒与灵动岛（只要未来的、升序、有上限）
	r.Get("/records/upcoming", h.listUpcomingRecords)
	// 时间冲突检测：新建/编辑表单实时查询时段重叠的既有演出（仅提示，不阻止保存）
	r.Get("/records/conflicts", h.getTimeConflicts)
	r.Post("/records", h.createRecord)
	r.Post("/records/import", h.importRecords)
	r.Post("/records/align-venues", h.alignVenues)
	r.Post("/records/batch", h.batchUpdate)
	r.Post("/records/batch/delete", h.batchDelete)
	r.Get("/records/{id}", h.getRecord)
	r.Put("/records/{id}", h.updateRecord)
	r.Delete("/records/{id}", h.deleteRecord)

	// 票根/现场照（多图）
	r.Get("/records/{id}/photos", h.listRecordPhotos)
	r.Post("/records/{id}/photos", h.addRecordPhoto)

	// 费用补全：集中查漏补缺历史遗留的「未填写 / 0 元」费用字段
	r.Get("/costs/pending", h.getCostPending)
	r.Post("/costs/review", h.postCostReview)
	r.Post("/costs/unreview", h.postCostUnreview)

	// 货殖（huozhi）账单关联：解析本场演出绑定的账单
	r.Get("/records/{id}/bills", h.recordBills)
	// 表单填写时按 ID 预览账单
	r.Post("/huozhi/bills", h.lookupHuozhiBills)
	r.Delete("/records/{id}/photos/{pid}", h.deleteRecordPhoto)
	r.Post("/records/{id}/photos/reorder", h.reorderRecordPhotos)

	// 回收站（软删除，30 天后自动清理）
	r.Get("/records/deleted", h.listDeletedRecords)
	r.Post("/records/trash/purge", h.purgeRecordsTrash)
	r.Post("/records/{id}/restore", h.restoreRecord)
	r.Delete("/records/{id}/purge", h.purgeRecord)

	r.Get("/categories", h.listCategories)
	r.Post("/categories", h.createCategory)
	r.Post("/categories/reorder", h.reorderCategories)
	r.Put("/categories/{id}", h.updateCategory)
	r.Delete("/categories/{id}", h.deleteCategory)

	r.Get("/dramas", h.listDramas)
	r.Get("/dramas/tree", h.listDramaTree)
	r.Post("/dramas", h.createDrama)
	r.Post("/dramas/reorder", h.reorderDramas)
	// 合并重复剧目（source 并入 target）。dry_run 默认预览，与 MCP 侧口径一致。
	r.Post("/dramas/merge", h.mergeDramas)
	r.Get("/dramas/{id}", h.getDramaDetail)
	r.Put("/dramas/{id}", h.updateDrama)
	r.Delete("/dramas/{id}", h.deleteDrama)
	r.Post("/dramas/{id}/zhezis", h.createZhezi)
	r.Post("/dramas/{id}/zhezis/reorder", h.reorderZhezis)
	r.Put("/zhezis/{id}", h.updateZhezi)
	r.Delete("/zhezis/{id}", h.deleteZhezi)

	r.Get("/artists", h.listArtists)
	r.Post("/artists", h.createArtist)
	r.Post("/artists/reorder", h.reorderArtists)
	// 合并重复演员（source 并入 target）。
	r.Post("/artists/merge", h.mergeArtists)
	r.Get("/artists/{id}", h.getArtistDetail)
	r.Put("/artists/{id}", h.updateArtist)
	r.Delete("/artists/{id}", h.deleteArtist)
	r.Get("/artists/tree", h.listArtistTree)

	// 场馆层：以 records.address 为唯一真源的去重实体，支持同址合并。
	r.Get("/venues", h.listVenues)
	r.Post("/venues", h.createVenue)
	r.Put("/venues/{id}", h.updateVenue)
	r.Delete("/venues/{id}", h.deleteVenue)
	r.Post("/venues/merge", h.mergeVenues)
	r.Post("/venues/rescan", h.rescanVenues)

	r.Get("/stats", h.getStats)
	r.Get("/dashboard", h.getDashboard)
	r.Get("/analytics", h.getAnalytics)
	r.Get("/analytics/yearly", h.getYearlyReport)
	r.Get("/calendar", h.getCalendar)
	r.Get("/calendar.ics", h.getICS)
	// 中国节假日（含调休 / 补班）：日历页角标展示用
	r.Get("/holidays", h.getHolidays)
	r.Get("/map/points", h.getMapPoints)

	r.Route("/covers", func(r chi.Router) {
		r.Get("/", h.listCovers)
		r.Get("/duplicates", h.getCoverDuplicates)
		r.Post("/merge", h.mergeCovers)
		r.Get("/orphans", h.getCoverOrphans)
		r.Post("/cleanup", h.cleanupCovers)
		r.Post("/trash/purge", h.purgeTrash)
		r.Post("/thumbs", h.regenerateThumbs)
		r.Post("/convert", h.convertCover)
		r.Post("/convert-batch", h.convertBatchCovers)
	})

	r.Get("/autocomplete/{field}", h.getAutocomplete)
	r.Get("/field/{field}/{value}", h.getByField)

	r.Get("/settings", h.getSettings)
	r.Put("/settings", h.updateSettings)
	r.Post("/settings/test-s3", h.testS3Connection)
	r.Post("/settings/test-huozhi", h.testHuozhiConnection)

	// AI 填写：从粘贴文本提取结构化演出字段（密钥仅存于服务端）
	r.Post("/ai/parse", h.parseAI)

	r.Post("/upload", h.uploadFile)
	r.Get("/export", h.exportRecords)
	r.Post("/backup/restore", h.backupRestore)
	r.Post("/backup/run", h.runBackupNow)
	r.Get("/backup/list", h.listBackups)
	r.Get("/backup/download", h.downloadBackup)
	r.Post("/backup/restore-from", h.restoreFromBackup)
	r.Delete("/backup", h.deleteBackup)
	r.Delete("/backup/all", h.deleteAllBackups)
	r.Post("/backup/prune", h.pruneBackups)
	r.Post("/storage/migrate-to-s3", h.migrateToS3)

	return r
}

// Request-body caps. JSON endpoints get a small allowance; the multipart
// import/restore endpoints legitimately carry full export archives.
const (
	defaultBodyLimit = 4 << 20   // 4MB for JSON payloads
	importBodyLimit  = 640 << 20 // import/restore archives (original exports can be hundreds of MB)
	uploadBodyLimit  = 40 << 20  // single cover upload (8MB file + multipart overhead)
)

// bodyLimitMiddleware wraps r.Body with http.MaxBytesReader using a
// per-endpoint limit. The endpoints below are matched by suffix because this
// router is mounted under /api.
func bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(defaultBodyLimit)
		switch {
		case strings.HasSuffix(r.URL.Path, "/records/import"),
			strings.HasSuffix(r.URL.Path, "/backup/restore"):
			limit = importBodyLimit
		case strings.HasSuffix(r.URL.Path, "/upload"):
			limit = uploadBodyLimit
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(w, r)
	})
}

func jsonResp(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, status int, msg string) {
	jsonResp(w, status, map[string]string{"error": msg})
}

// jsonInternalErr 记录内部错误原文，对外只回通用文案，避免把 SQL / 路径带给前端。
func jsonInternalErr(w http.ResponseWriter, err error) {
	log.Printf("[handlers] internal error: %v", err)
	jsonErr(w, http.StatusInternalServerError, "服务器内部错误，请稍后重试")
}

// jsonValidationErr 把 db 层的业务校验错误按指定 4xx 返回；其它错误按 500 处理。
func jsonValidationErr(w http.ResponseWriter, status int, err error) {
	if db.IsValidation(err) {
		jsonErr(w, status, err.Error())
		return
	}
	jsonInternalErr(w, err)
}

// jsonBadForm 返回表单解析失败的通用文案；解析器细节只进日志。
func jsonBadForm(w http.ResponseWriter, err error) {
	log.Printf("[handlers] invalid multipart form: %v", err)
	jsonErr(w, 400, "上传内容不是合法的表单数据，请刷新页面后重试")
}

// normalizeRecord fills derived fields (id, date<->dateText) before persist.
func normalizeRecord(r *models.RecordRequest) {
	if r.Date == 0 && r.DateText != "" {
		for _, f := range []string{"2006-01-02 15:04", "2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02"} {
			if t, err := time.ParseInLocation(f, r.DateText, time.Local); err == nil {
				r.Date = t.Unix()
				break
			}
		}
	}
	if r.Date != 0 && r.DateText == "" {
		r.DateText = time.Unix(r.Date, 0).Format("2006-01-02 15:04")
	}
	if r.PriceCurrency == "" {
		r.PriceCurrency = "CNY"
	}
	if r.PayPriceCurrency == "" {
		r.PayPriceCurrency = "CNY"
	}
	if r.OtherCostCurrency == "" {
		r.OtherCostCurrency = "CNY"
	}
}

func (h *Handler) listRecords(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := db.RecordFilter{}
	f.Query = q.Get("q")
	f.Category = q.Get("category")
	f.City = q.Get("city")
	if y := q.Get("year"); y != "" {
		f.Year, _ = strconv.Atoi(y)
	}
	if m := q.Get("month"); m != "" {
		f.Month, _ = strconv.Atoi(m)
	}
	f.Start = q.Get("start")
	f.End = q.Get("end")
	f.DramaID = q.Get("drama")
	f.ArtistID = q.Get("artist")
	f.ZheziID = q.Get("zhezi")
	f.Missing = q.Get("missing")
	// missing_mode=all → 全部所列字段都为空；默认 any → 任一为空（历史语义）。
	f.MissingMode = strings.ToLower(q.Get("missing_mode"))
	f.Channel = q.Get("channel")
	f.Company = q.Get("company")
	f.Address = q.Get("address")
	if v := q.Get("rating_min"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			f.RatingMin = n
			f.HasRatingMin = true
		}
	}
	if v := q.Get("price_min"); v != "" {
		f.PriceMin, _ = strconv.ParseFloat(v, 64)
	}
	if v := q.Get("price_max"); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			f.PriceMax = n
			f.HasPriceMax = true
		}
	}
	// status=0（正常）必须能真正生效：此前用 ActiveStatus > 0 判断，「正常」
	// 与「未传」无法区分，筛选面板选「正常」等于没筛。
	if v := q.Get("status"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			f.ActiveStatus = n
			f.HasActiveStatus = true
		}
	}
	// active_status=0,2 — multi-select from the client's status preferences.
	// Applied server-side so `total` only counts statuses the user displays.
	if v := q.Get("active_status"); v != "" {
		for _, p := range strings.Split(v, ",") {
			if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
				f.Statuses = append(f.Statuses, n)
			}
		}
	}
	if q.Get("exact") == "1" || q.Get("exact") == "true" {
		f.Exact = true
	}
	if v := q.Get("limit"); v != "" {
		f.Limit, _ = strconv.Atoi(v)
	}
	if v := q.Get("offset"); v != "" {
		f.Offset, _ = strconv.Atoi(v)
	}

	// total 计数不受 limit/offset 影响，始终返回完整匹配数
	countFilter := f
	countFilter.Limit = 0
	countFilter.Offset = 0
	total, err := h.db.CountRecordsContext(r.Context(), countFilter)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}

	recs, err := h.db.ListRecordsContext(r.Context(), f)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]interface{}{
		"records":          recs,
		"total":            total,
		"search_truncated": db.SearchQueryTruncated(f.Query),
	})
}

func (h *Handler) listAllRecords(w http.ResponseWriter, r *http.Request) {
	// Explicit "everything" endpoint: exempt from the list row caps.
	recs, err := h.db.ListRecordsContext(r.Context(), db.RecordFilter{NoLimit: true})
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, recs)
}

func (h *Handler) searchRecords(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if q == "" {
		jsonResp(w, 200, []models.Record{})
		return
	}
	recs, err := h.db.ListRecordsContext(r.Context(), db.RecordFilter{Query: q})
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, recs)
}

func (h *Handler) getRecord(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	rec, err := h.db.GetRecord(id)
	if err != nil {
		jsonErr(w, 404, "record not found")
		return
	}
	jsonResp(w, 200, rec)
}

func (h *Handler) createRecord(w http.ResponseWriter, r *http.Request) {
	var req models.RecordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if req.Name == "" {
		jsonErr(w, 400, "name is required")
		return
	}
	// 演出时间必填：date 与 date_text 同时为空会落库成 0，前端显示 1970-01-01。
	if req.Date == 0 && req.DateText == "" {
		jsonErr(w, 400, "date is required (provide date or date_text)")
		return
	}
	normalizeRecord(&req)

	rec, err := h.db.CreateRecord(req)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 201, rec)
}

func (h *Handler) updateRecord(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req models.RecordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	// 更新不强制带时间：PUT 是部分更新语义，「不带 date」应保持原值，
	// 一刀切会误伤「只改封面 / 只改票价」这类调用；清空时间的拦截交给前端表单。
	normalizeRecord(&req)

	rec, err := h.db.UpdateRecord(id, req)
	if err != nil {
		jsonErr(w, 404, "record not found")
		return
	}
	jsonResp(w, 200, rec)
}

func (h *Handler) deleteRecord(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := h.db.DeleteRecord(id); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "deleted"})
}

// GET /api/records/{id}/photos — 票根/现场照列表。
func (h *Handler) listRecordPhotos(w http.ResponseWriter, r *http.Request) {
	photos, err := h.db.ListRecordPhotos(chi.URLParam(r, "id"))
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]interface{}{"photos": photos})
}

// POST /api/records/{id}/photos {"key": ...} — 关联一张已上传的图片。
func (h *Handler) addRecordPhoto(w http.ResponseWriter, r *http.Request) {
	recordID := chi.URLParam(r, "id")
	var req struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Key == "" {
		jsonErr(w, 400, "key is required")
		return
	}
	if !h.storage.CoverExists(req.Key) {
		jsonErr(w, 400, "unknown image key: "+req.Key)
		return
	}
	photo, err := h.db.AddRecordPhoto(recordID, req.Key)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 201, photo)
}

// DELETE /api/records/{id}/photos/{pid} — 移除一张照片的关联
// （图片本体内容寻址，留待封面清理统一回收）。
func (h *Handler) deleteRecordPhoto(w http.ResponseWriter, r *http.Request) {
	if err := h.db.DeleteRecordPhoto(chi.URLParam(r, "id"), chi.URLParam(r, "pid")); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "deleted"})
}

// POST /api/records/{id}/photos/reorder {"ids": [...]} — 照片排序。
func (h *Handler) reorderRecordPhotos(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if err := h.db.ReorderRecordPhotos(chi.URLParam(r, "id"), req.IDs); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "reordered"})
}

// GET /api/records/deleted — 回收站列表。
func (h *Handler) listDeletedRecords(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	recs, err := h.db.ListDeletedRecords(limit, offset)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	total, _ := h.db.DeletedCount()
	jsonResp(w, 200, map[string]interface{}{"records": recs, "total": total})
}

// POST /api/records/{id}/restore — 从回收站恢复。
func (h *Handler) restoreRecord(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := h.db.RestoreRecord(id); err != nil {
		jsonValidationErr(w, 404, err)
		return
	}
	rec, err := h.db.GetRecord(id)
	if err != nil {
		jsonErr(w, 404, "record not found")
		return
	}
	jsonResp(w, 200, rec)
}

// DELETE /api/records/{id}/purge — 彻底删除（不可恢复）。
func (h *Handler) purgeRecord(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if wantsDryRun(r) {
		ok, err := h.db.RecordExists(id)
		if err != nil {
			jsonInternalErr(w, err)
			return
		}
		jsonResp(w, 200, map[string]any{"dry_run": true, "matched": boolToInt(ok)})
		return
	}
	if err := h.db.PurgeRecord(id); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "purged"})
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// POST /api/records/trash/purge — 清空回收站。
func (h *Handler) purgeRecordsTrash(w http.ResponseWriter, r *http.Request) {
	if wantsDryRun(r) {
		n, err := h.db.CountDeletedRecords()
		if err != nil {
			jsonInternalErr(w, err)
			return
		}
		jsonResp(w, 200, map[string]any{"dry_run": true, "matched": n})
		return
	}
	recs, err := h.db.ListDeletedRecords(0, 0)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	purged := 0
	for _, rec := range recs {
		if err := h.db.PurgeRecord(rec.ID); err == nil {
			purged++
		}
	}
	jsonResp(w, 200, map[string]interface{}{"purged": purged})
}

// POST /records/align-venues — 存量对齐：按地址分组，用各组里已有的坐标
// 回填同地址的其他记录，保证「同场馆唯一经纬度」。
func (h *Handler) alignVenues(w http.ResponseWriter, r *http.Request) {
	res, err := h.db.AlignVenueCoordinates()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, res)
}

func (h *Handler) batchUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`

		// 每个字段为 nil 表示不修改；非 nil 则按指定操作更新
		Name          *string              `json:"name,omitempty"`
		CategoryName  *string              `json:"category_name,omitempty"`
		CategoryNames *models.BatchArrayOp `json:"category_names,omitempty"`
		Rating        *int                 `json:"rating,omitempty"`
		ActiveStatus  *int                 `json:"active_status,omitempty"`
		City          *string              `json:"city,omitempty"`
		Address       *string              `json:"address,omitempty"`
		Channel       *string              `json:"channel,omitempty"`
		Company       *string              `json:"company,omitempty"`
		Friends       *string              `json:"friends,omitempty"`
		Remark        *string              `json:"remark,omitempty"`
		Seat          *string              `json:"seat,omitempty"`
		DateText      *string              `json:"date_text,omitempty"`
		Coordinate    *models.Coordinate   `json:"coordinate,omitempty"`

		Price             *float64 `json:"price,omitempty"`
		PriceCurrency     *string  `json:"price_currency,omitempty"`
		PayPrice          *float64 `json:"pay_price,omitempty"`
		PayPriceCurrency  *string  `json:"pay_price_currency,omitempty"`
		OtherCost         *float64 `json:"other_cost,omitempty"`
		OtherCostCurrency *string  `json:"other_cost_currency,omitempty"`

		// 数组字段支持三种操作：set(替换)、append(追加)、remove(移除)
		DramaIDs    *models.BatchArrayOp `json:"drama_ids,omitempty"`
		ZheziIDs    *models.BatchArrayOp `json:"zhezi_ids,omitempty"`
		Play        *models.BatchArrayOp `json:"play,omitempty"`
		Guest       *models.BatchArrayOp `json:"guest,omitempty"`
		ArtistNames *models.BatchArrayOp `json:"artist_names,omitempty"`

		// 只预览不落库（与 MCP 侧 batch_update_records 的 dry_run 同义）。
		// 默认 false：这两个端点在加入 dry_run 之前就是「直接执行」，保持向后兼容，
		// 由前端先带 true 预览影响面、再带 false 真正提交。
		DryRun *bool `json:"dry_run,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if len(req.IDs) == 0 {
		jsonErr(w, 400, "no ids provided")
		return
	}
	if req.DryRun != nil && *req.DryRun {
		n, err := h.db.CountRecordsByIDs(req.IDs)
		if err != nil {
			jsonInternalErr(w, err)
			return
		}
		jsonResp(w, 200, map[string]any{"dry_run": true, "matched": n})
		return
	}
	updated, err := h.db.BatchUpdateRecords(models.BatchUpdateParams{
		IDs:               req.IDs,
		Name:              req.Name,
		CategoryName:      req.CategoryName,
		CategoryNames:     req.CategoryNames,
		Rating:            req.Rating,
		ActiveStatus:      req.ActiveStatus,
		City:              req.City,
		Address:           req.Address,
		Channel:           req.Channel,
		Company:           req.Company,
		Friends:           req.Friends,
		Remark:            req.Remark,
		Seat:              req.Seat,
		DateText:          req.DateText,
		Coordinate:        req.Coordinate,
		Price:             req.Price,
		PriceCurrency:     req.PriceCurrency,
		PayPrice:          req.PayPrice,
		PayPriceCurrency:  req.PayPriceCurrency,
		OtherCost:         req.OtherCost,
		OtherCostCurrency: req.OtherCostCurrency,
		DramaIDs:          req.DramaIDs,
		ZheziIDs:          req.ZheziIDs,
		Play:              req.Play,
		Guest:             req.Guest,
		ArtistNames:       req.ArtistNames,
	})
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]interface{}{"updated": updated})
}

func (h *Handler) batchDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
		// 默认 false（向后兼容），前端先带 true 预览再带 false 提交。
		DryRun *bool `json:"dry_run,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if len(req.IDs) == 0 {
		jsonErr(w, 400, "no ids provided")
		return
	}
	if req.DryRun != nil && *req.DryRun {
		n, err := h.db.CountRecordsByIDs(req.IDs)
		if err != nil {
			jsonInternalErr(w, err)
			return
		}
		jsonResp(w, 200, map[string]any{"dry_run": true, "matched": n})
		return
	}
	deleted, err := h.db.BatchDeleteRecords(req.IDs)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]interface{}{"deleted": deleted})
}

func (h *Handler) listCategories(w http.ResponseWriter, r *http.Request) {
	cats, err := h.db.ListCategories()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, cats)
}

func (h *Handler) createCategory(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID        string   `json:"id"`
		Name      string   `json:"name"`
		ActiveIDs []string `json:"activeIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		jsonErr(w, 400, "name is required")
		return
	}
	// 剧种表没有唯一约束，此前客户端传什么就建什么。按归一化名称挡一道重复，
	// 否则「昆剧」「昆 剧」「昆剧 」会成为三个互不相干的剧种。
	if dup, err := h.db.FindCategoryByName(name); err == nil && dup != "" {
		jsonErr(w, 409, "同名剧种已存在："+dup)
		return
	}
	cat := models.Category{ID: req.ID, Name: name, ActiveIDs: req.ActiveIDs}
	if cat.ActiveIDs == nil {
		cat.ActiveIDs = []string{}
	}
	if err := h.db.UpsertCategory(&cat); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 201, cat)
}

func (h *Handler) updateCategory(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req struct {
		Name      string   `json:"name"`
		ActiveIDs []string `json:"activeIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		jsonErr(w, 400, "name is required")
		return
	}
	// 改名同样要避免与既有剧种（按归一化名称）撞车，但要排除自己。
	if dupID, err := h.db.FindCategoryByName(name); err == nil && dupID != "" && dupID != id {
		jsonErr(w, 409, "已有同名剧种，请改用合并")
		return
	}
	cat := models.Category{ID: id, Name: name, ActiveIDs: req.ActiveIDs}
	if cat.ActiveIDs == nil {
		cat.ActiveIDs = []string{}
	}
	if err := h.db.UpsertCategory(&cat); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, cat)
}

func (h *Handler) deleteCategory(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// 删除会级联改写所有记录的 category_names；?dry_run=1 先看影响面。
	if wantsDryRun(r) {
		n, err := h.db.PreviewDeleteCategory(id)
		if err != nil {
			jsonInternalErr(w, err)
			return
		}
		jsonResp(w, 200, map[string]any{"dry_run": true, "recordsAffected": n})
		return
	}
	n, err := h.db.DeleteCategory(id)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]any{"message": "deleted", "recordsAffected": n})
}

// ---------- Dramas & Zhezis ----------

type dramaReq struct {
	Name          string   `json:"name"`
	Aliases       []string `json:"aliases"`
	CategoryName  string   `json:"categoryName"`
	CategoryNames []string `json:"categoryNames"`
	Remark        string   `json:"remark"`
}

type zheziReq struct {
	Name    string   `json:"name"`
	Aliases []string `json:"aliases"`
	Remark  string   `json:"remark"`
}

func (h *Handler) listDramaTree(w http.ResponseWriter, r *http.Request) {
	tree, err := h.db.ListDramaTree()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, tree)
}

func (h *Handler) listDramas(w http.ResponseWriter, r *http.Request) {
	dramas, err := h.db.ListDramas()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, dramas)
}

func (h *Handler) createDrama(w http.ResponseWriter, r *http.Request) {
	var req dramaReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		jsonErr(w, 400, "name is required")
		return
	}
	d, err := h.db.SaveDrama(models.Drama{Name: strings.TrimSpace(req.Name), Aliases: req.Aliases, CategoryNames: req.CategoryNames, Remark: req.Remark})
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 201, d)
}

func (h *Handler) getDramaDetail(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	d, err := h.db.GetDramaDetail(id)
	if err != nil {
		jsonErr(w, 404, "drama not found")
		return
	}
	jsonResp(w, 200, d)
}

func (h *Handler) updateDrama(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req dramaReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		jsonErr(w, 400, "name is required")
		return
	}
	d, err := h.db.SaveDrama(models.Drama{ID: id, Name: strings.TrimSpace(req.Name), Aliases: req.Aliases, CategoryNames: req.CategoryNames, Remark: req.Remark})
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, d)
}

func (h *Handler) deleteDrama(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// 删除会连带折子与 record_dramas 关联；?dry_run=1 先看影响面。
	if wantsDryRun(r) {
		n, err := h.db.PreviewDeleteDrama(id)
		if err != nil {
			jsonInternalErr(w, err)
			return
		}
		jsonResp(w, 200, map[string]any{"dry_run": true, "recordsAffected": n})
		return
	}
	if err := h.db.DeleteDrama(id); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "deleted"})
}

func (h *Handler) createZhezi(w http.ResponseWriter, r *http.Request) {
	dramaID := chi.URLParam(r, "id")
	var req zheziReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		jsonErr(w, 400, "name is required")
		return
	}
	z, err := h.db.CreateZhezi(models.Zhezi{DramaID: dramaID, Name: strings.TrimSpace(req.Name), Aliases: req.Aliases, Remark: req.Remark})
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 201, z)
}

func (h *Handler) updateZhezi(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req zheziReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		jsonErr(w, 400, "name is required")
		return
	}
	z, err := h.db.UpdateZhezi(models.Zhezi{ID: id, Name: strings.TrimSpace(req.Name), Aliases: req.Aliases, Remark: req.Remark})
	if err != nil {
		jsonErr(w, 404, "zhezi not found")
		return
	}
	jsonResp(w, 200, z)
}

func (h *Handler) deleteZhezi(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if wantsDryRun(r) {
		n, err := h.db.PreviewDeleteZhezi(id)
		if err != nil {
			jsonInternalErr(w, err)
			return
		}
		jsonResp(w, 200, map[string]any{"dry_run": true, "recordsAffected": n})
		return
	}
	if err := h.db.DeleteZhezi(id); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "deleted"})
}

func (h *Handler) reorderZhezis(w http.ResponseWriter, r *http.Request) {
	dramaID := chi.URLParam(r, "id")
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if err := h.db.ReorderZhezis(dramaID, req.IDs); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "reordered"})
}

// POST /dramas/reorder {"ids":[...]} — manual ordering of dramas (first = top).
func (h *Handler) reorderDramas(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if err := h.db.ReorderDramas(req.IDs); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "reordered"})
}

// ---------- Artists (演员) ----------

func (h *Handler) listArtists(w http.ResponseWriter, r *http.Request) {
	artists, err := h.db.ListArtists()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, artists)
}

func (h *Handler) createArtist(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name       string   `json:"name"`
		Aliases    []string `json:"aliases"`
		Remark     string   `json:"remark"`
		Cover      string   `json:"cover"`
		CoverFile  string   `json:"coverFile"`
		CoverThumb string   `json:"coverThumb"`
		Bio        string   `json:"bio"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		jsonErr(w, 400, "name is required")
		return
	}
	a, err := h.db.SaveArtist(models.Artist{
		Name:       strings.TrimSpace(req.Name),
		Aliases:    req.Aliases,
		Remark:     req.Remark,
		Cover:      req.Cover,
		CoverFile:  req.CoverFile,
		CoverThumb: req.CoverThumb,
		Bio:        req.Bio,
	})
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 201, a)
}

func (h *Handler) getArtistDetail(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	a, err := h.db.GetArtistDetail(id)
	if err != nil {
		jsonErr(w, 404, "artist not found")
		return
	}
	jsonResp(w, 200, a)
}

func (h *Handler) updateArtist(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req struct {
		Name       string   `json:"name"`
		Aliases    []string `json:"aliases"`
		Remark     string   `json:"remark"`
		Cover      string   `json:"cover"`
		CoverFile  string   `json:"coverFile"`
		CoverThumb string   `json:"coverThumb"`
		Bio        string   `json:"bio"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		jsonErr(w, 400, "name is required")
		return
	}
	a, err := h.db.SaveArtist(models.Artist{
		ID:         id,
		Name:       strings.TrimSpace(req.Name),
		Aliases:    req.Aliases,
		Remark:     req.Remark,
		Cover:      req.Cover,
		CoverFile:  req.CoverFile,
		CoverThumb: req.CoverThumb,
		Bio:        req.Bio,
	})
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, a)
}

func (h *Handler) deleteArtist(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if wantsDryRun(r) {
		n, err := h.db.PreviewDeleteArtist(id)
		if err != nil {
			jsonInternalErr(w, err)
			return
		}
		jsonResp(w, 200, map[string]any{"dry_run": true, "recordsAffected": n})
		return
	}
	if err := h.db.DeleteArtist(id); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "deleted"})
}

// mergeRequest is the shared body for POST /artists/merge and /dramas/merge.
type mergeRequest struct {
	SourceID string `json:"source_id"`
	TargetID string `json:"target_id"`
	// DryRun defaults to true: omitting it previews instead of merging, matching
	// the MCP tools' default. Pass false explicitly to actually merge.
	DryRun *bool `json:"dry_run"`
}

// dryRunDefaultTrue resolves an optional dry_run body field whose default is
// "preview only" (used by the merge endpoints, matching the MCP tools).
func dryRunDefaultTrue(v *bool) bool {
	return v == nil || *v
}

// wantsDryRun reports whether a request asked for a preview only. Accepted as
// ?dry_run=1 on any verb so DELETE endpoints (which have no body) can preview too.
func wantsDryRun(r *http.Request) bool {
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("dry_run")))
	return v == "1" || v == "true" || v == "yes"
}

// POST /api/artists/merge — 合并重复演员档案（source 并入 target，source 被删除）。
// dry_run 默认 true，只返回影响面预览。
func (h *Handler) mergeArtists(w http.ResponseWriter, r *http.Request) {
	var req mergeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	dry := dryRunDefaultTrue(req.DryRun)
	if dry {
		p, err := h.db.PreviewMergeArtists(req.SourceID, req.TargetID)
		if err != nil {
			jsonValidationErr(w, 400, err)
			return
		}
		jsonResp(w, 200, map[string]any{"dry_run": true, "preview": p})
		return
	}
	res, err := h.db.MergeArtists(req.SourceID, req.TargetID)
	if err != nil {
		jsonValidationErr(w, 400, err)
		return
	}
	jsonResp(w, 200, map[string]any{"dry_run": false, "result": res})
}

// POST /api/dramas/merge — 合并重复剧目档案（含折子改挂与同名折子去重）。
func (h *Handler) mergeDramas(w http.ResponseWriter, r *http.Request) {
	var req mergeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	dry := dryRunDefaultTrue(req.DryRun)
	if dry {
		p, err := h.db.PreviewMergeDramas(req.SourceID, req.TargetID)
		if err != nil {
			jsonValidationErr(w, 400, err)
			return
		}
		jsonResp(w, 200, map[string]any{"dry_run": true, "preview": p})
		return
	}
	res, err := h.db.MergeDramas(req.SourceID, req.TargetID)
	if err != nil {
		jsonValidationErr(w, 400, err)
		return
	}
	jsonResp(w, 200, map[string]any{"dry_run": false, "result": res})
}

// GET /api/venues — 返回带实时记录数与疑似重复分组的场馆列表。
func (h *Handler) listVenues(w http.ResponseWriter, r *http.Request) {
	venues, err := h.db.ListVenues()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, venues)
}

type venueBody struct {
	Name string  `json:"name"`
	City string  `json:"city"`
	Lat  float64 `json:"lat"`
	Lng  float64 `json:"lng"`
}

// POST /api/venues — 新建场馆。
func (h *Handler) createVenue(w http.ResponseWriter, r *http.Request) {
	var body venueBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	venue, err := h.db.CreateVenue(body.Name, body.City, body.Lat, body.Lng)
	if err != nil {
		jsonValidationErr(w, 400, err)
		return
	}
	jsonResp(w, 201, venue)
}

// PUT /api/venues/{id} — 改名/改城市/改坐标；改名会同步改写演出地址。
func (h *Handler) updateVenue(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var body venueBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if err := h.db.UpdateVenue(id, body.Name, body.City, body.Lat, body.Lng); err != nil {
		jsonValidationErr(w, 400, err)
		return
	}
	venue, err := h.db.GetVenue(id)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, venue)
}

// DELETE /api/venues/{id} — 仅允许删除没有演出引用的场馆。
func (h *Handler) deleteVenue(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := h.db.DeleteVenue(id); err != nil {
		jsonValidationErr(w, 400, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "deleted"})
}

// mergeVenuesRequest supports folding multiple source venues into one target.
type mergeVenuesRequest struct {
	TargetID  string   `json:"target_id"`
	SourceIDs []string `json:"source_ids"`
	DryRun    *bool    `json:"dry_run"`
}

// POST /api/venues/merge — 合并同址场馆（sources 并入 target，改写对应记录
// 的 address 为规范名，合并别名，删除 source 行）。dry_run 默认 true（预览）。
func (h *Handler) mergeVenues(w http.ResponseWriter, r *http.Request) {
	var req mergeVenuesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if req.TargetID == "" || len(req.SourceIDs) == 0 {
		jsonErr(w, 400, "需要提供 target_id 与至少一个 source_ids")
		return
	}
	dry := dryRunDefaultTrue(req.DryRun)
	if dry {
		p, err := h.db.PreviewMergeVenues(req.TargetID, req.SourceIDs)
		if err != nil {
			jsonValidationErr(w, 400, err)
			return
		}
		jsonResp(w, 200, map[string]any{"dry_run": true, "preview": p})
		return
	}
	rewritten, err := h.db.MergeVenues(req.TargetID, req.SourceIDs)
	if err != nil {
		jsonValidationErr(w, 400, err)
		return
	}
	// 合并后刷新场馆层（清理被改写的零记录行、纳入新地址）。
	if _, _, rerr := h.db.RescanVenues(); rerr != nil {
		jsonInternalErr(w, rerr)
		return
	}
	jsonResp(w, 200, map[string]any{"dry_run": false, "records_rewritten": rewritten})
}

// POST /api/venues/rescan — 重新同步场馆层与当前记录（新增未代表的地址，
// 删除无记录的僵尸场馆）。合并后建议调用以刷新分组。
func (h *Handler) rescanVenues(w http.ResponseWriter, r *http.Request) {
	added, removed, err := h.db.RescanVenues()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]any{"added": added, "removed": removed})
}

// POST /artists/reorder {"ids":[...]} — manual ordering of artists (first = top).
func (h *Handler) reorderArtists(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if err := h.db.ReorderArtists(req.IDs); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "reordered"})
}

// GET /artists/tree — lightweight id+name pairs for the record-form picker.
func (h *Handler) listArtistTree(w http.ResponseWriter, r *http.Request) {
	tree, err := h.db.ListArtistTree()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, tree)
}

// POST /categories/reorder {"ids":[...]} — manual ordering of categories.
func (h *Handler) reorderCategories(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	if err := h.db.ReorderCategories(req.IDs); err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "reordered"})
}

func (h *Handler) getStats(w http.ResponseWriter, r *http.Request) {
	if s, ok := h.statsCache.get(); ok {
		jsonResp(w, 200, s)
		return
	}
	stats, err := h.db.GetStats()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	h.statsCache.set(stats)
	jsonResp(w, 200, stats)
}

func (h *Handler) getDashboard(w http.ResponseWriter, r *http.Request) {
	if s, ok := h.dashboardCache.get(); ok {
		jsonResp(w, 200, s)
		return
	}
	stats, err := h.db.GetDashboardStats()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	h.dashboardCache.set(stats)
	jsonResp(w, 200, stats)
}

func (h *Handler) getAnalytics(w http.ResponseWriter, r *http.Request) {
	if d, ok := h.analyticsCache.get(); ok {
		jsonResp(w, 200, d)
		return
	}
	data, err := h.db.GetAnalytics()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	h.analyticsCache.set(data)
	jsonResp(w, 200, data)
}

// getYearlyReport serves the calendar-year viewing report:
//
//	GET /api/analytics/yearly?year=2026  (year omitted → current year)
func (h *Handler) getYearlyReport(w http.ResponseWriter, r *http.Request) {
	year := time.Now().Year()
	if y := r.URL.Query().Get("year"); y != "" {
		if v, err := strconv.Atoi(y); err == nil && v > 0 {
			year = v
		}
	}
	if m, ok := h.yearlyCache.get(); ok {
		if rep, ok := m[year]; ok {
			jsonResp(w, 200, rep)
			return
		}
	}
	rep, err := h.db.GetYearlyReport(year)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	m := map[int]*models.YearlyReport{}
	if old, ok := h.yearlyCache.get(); ok {
		for k, v := range old {
			m[k] = v
		}
	}
	m[year] = rep
	h.yearlyCache.set(m)
	jsonResp(w, 200, rep)
}

// getMapPoints serves the lightweight payload for the map page: only records
// that carry coordinates, and only the fields the map renders. The generic
// /api/records response is ~12x larger for the same data (720KB vs ~60KB),
// most of it remark/artist JSON the map never reads.
func (h *Handler) getMapPoints(w http.ResponseWriter, r *http.Request) {
	pts, err := h.db.ListMapPoints()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, pts)
}

func (h *Handler) getCalendar(w http.ResponseWriter, r *http.Request) {
	year := time.Now().Year()
	month := int(time.Now().Month())
	// 解析失败或越界时保留「当前月」默认值：
	// - Atoi 失败得到 0 会查询公元元年，表现为莫名空日历；
	// - month=0/13 会被 time.Date 规范化到相邻年份，静默错位一个月。
	if y := r.URL.Query().Get("year"); y != "" {
		if v, err := strconv.Atoi(y); err == nil {
			year = v
		}
	}
	if m := r.URL.Query().Get("month"); m != "" {
		if v, err := strconv.Atoi(m); err == nil && v >= 1 && v <= 12 {
			month = v
		}
	}
	events, err := h.db.GetCalendarEvents(year, month)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	// 月度小结按「货殖账单优先、否则记录内费用」计算；账单在此解析并挂到
	// 事件上，前端再做跨事件去重（见 fillCalendarHuozhi）。
	h.fillCalendarHuozhi(r.Context(), events)
	jsonResp(w, 200, events)
}

// getHolidays returns the China holiday layout for one year so the calendar
// can render 休/班 badges (including 调休补班日):
//
//	GET /api/holidays?year=2026
//	→ {"year":2026,"days":{"2026-10-01":{"name":"国庆节","off":true}, ...}}
//
// 缺少年份数据（如放假通知尚未发布的年份）返回空 days，前端静默降级。
func (h *Handler) getHolidays(w http.ResponseWriter, r *http.Request) {
	year := time.Now().Year()
	if y := r.URL.Query().Get("year"); y != "" {
		if v, err := strconv.Atoi(y); err == nil && v >= 2000 && v <= 2100 {
			year = v
		}
	}
	days, err := h.db.ListHolidayDays(year)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	m := make(map[string]map[string]any, len(days))
	for _, d := range days {
		m[d.Date] = map[string]any{"name": d.Name, "off": d.IsOffDay}
	}
	jsonResp(w, 200, map[string]any{"year": year, "days": m})
}

// getTimeConflicts finds existing performances whose time window overlaps the
// slot being edited — the form shows a non-blocking warning so the user does
// not double-book a ticket:
//
//	GET /api/records/conflicts?start=<unix>&duration=<minutes>&exclude=<id>
//
// duration 缺省/为 0 时按默认 120 分钟估算（与表单默认时长一致）。
// See db.FindTimeOverlaps for the overlap semantics (statuses, estimation).
func (h *Handler) getTimeConflicts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	startStr := q.Get("start")
	if startStr == "" {
		jsonErr(w, 400, "start is required")
		return
	}
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil {
		jsonErr(w, 400, "invalid start")
		return
	}
	duration := 0
	if d := q.Get("duration"); d != "" {
		if v, err := strconv.Atoi(d); err == nil {
			duration = v
		}
	}
	recs, err := h.db.FindTimeOverlaps(start, duration, q.Get("exclude"), 20)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, recs)
}

func (h *Handler) getICS(w http.ResponseWriter, r *http.Request) {
	// Calendar subscription must contain every record: bypass the row caps.
	// 只取日历发布的状态，过滤下沉到 SQL，避免把已取消/未赴约的记录也载入内存。
	recs, err := h.db.ListRecordsContext(r.Context(), db.RecordFilter{
		Statuses: ics.StatusCalendar,
		NoLimit:  true,
	})
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	// Only 正常(0) and 想看(1) performances appear in the calendar feed;
	// 已取消(2)/未赴约(3) are excluded (product rule: calendar keeps normal
	// and want-to-watch only).
	recs = ics.FilterByStatus(recs, ics.StatusCalendar)
	// Resolve 折子 ids to names in one batch so DESCRIPTION can show 折子.
	zheziNames, _ := h.db.GetZheziNames(collectZheziIDs(recs))
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	// 默认 inline 以便日历客户端直接订阅；?dl=1 时作为文件下载。
	if r.URL.Query().Get("dl") == "1" {
		w.Header().Set("Content-Disposition", "attachment; filename=mujian.ics")
	} else {
		w.Header().Set("Content-Disposition", "inline; filename=mujian.ics")
	}
	w.Write([]byte(ics.GenerateCalendar(recs, h.cfg.Location(), zheziNames)))
}

// collectZheziIDs returns the deduplicated set of 折子 ids across records.
func collectZheziIDs(recs []models.Record) []string {
	seen := make(map[string]bool, len(recs))
	var ids []string
	for _, rec := range recs {
		for _, zid := range rec.ZheziIDs {
			if !seen[zid] {
				seen[zid] = true
				ids = append(ids, zid)
			}
		}
	}
	return ids
}

func (h *Handler) getAutocomplete(w http.ResponseWriter, r *http.Request) {
	field := chi.URLParam(r, "field")
	values, err := h.db.GetAutocomplete(field)
	if err != nil {
		jsonValidationErr(w, 400, err)
		return
	}
	jsonResp(w, 200, values)
}

func (h *Handler) getByField(w http.ResponseWriter, r *http.Request) {
	field := chi.URLParam(r, "field")
	value := chi.URLParam(r, "value")
	recs, err := h.db.GetByField(field, value)
	if err != nil {
		jsonValidationErr(w, 400, err)
		return
	}
	jsonResp(w, 200, recs)
}

func (h *Handler) getSettings(w http.ResponseWriter, r *http.Request) {
	resp := h.cfg.GetSettingsResponse()
	lastRun, lastErr := h.backup.Status()
	resp["last_backup_at"] = lastRun
	resp["backup_last_error"] = lastErr
	jsonResp(w, 200, resp)
}

// POST /api/backup/run — 手动触发一次备份，返回快照文件名。
func (h *Handler) runBackupNow(w http.ResponseWriter, r *http.Request) {
	name, err := h.backup.RunNow()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]interface{}{"file": name})
}

// GET /api/backup/list — 备份快照清单（新→旧）。
func (h *Handler) listBackups(w http.ResponseWriter, r *http.Request) {
	jsonResp(w, 200, map[string]interface{}{"backups": h.backup.List()})
}

// GET /api/backup/download?file= — 下载一份快照。
func (h *Handler) downloadBackup(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("file")
	data, err := h.backup.Read(name)
	if err != nil {
		if errors.Is(err, backup.ErrNotFound) {
			jsonErr(w, 404, "备份文件不存在")
			return
		}
		if errors.Is(err, backup.ErrInvalidName) {
			jsonErr(w, 400, err.Error())
			return
		}
		jsonInternalErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", name))
	w.Write(data)
}

// DELETE /api/backup?file= — 删除一份快照。
func (h *Handler) deleteBackup(w http.ResponseWriter, r *http.Request) {
	if err := h.backup.Delete(r.URL.Query().Get("file")); err != nil {
		if errors.Is(err, backup.ErrInvalidName) {
			jsonErr(w, 400, err.Error())
			return
		}
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]string{"message": "deleted"})
}

// POST /api/backup/prune {"keep": N} — 手工把快照裁剪到最新 N 份，返回删除数。
// keep 缺省或 <=0 时用配置的保留份数；不改配置本身，也不会触发新的备份。
// 用途：收敛历史堆积（调度缺陷留下的大量快照）。
func (h *Handler) pruneBackups(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Keep int `json:"keep"`
	}
	// 空 body 也要放行：此时按配置份数裁剪。
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Keep < 0 {
		jsonErr(w, 400, "keep 不能为负数")
		return
	}
	// 本地删除会同步删除 S3 上的同名副本（仅当已开启 S3 推送）。
	deleted, remoteDeleted, err := h.backup.PruneTo(req.Keep)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]interface{}{
		"deleted":        deleted,
		"remote_deleted": remoteDeleted,
		"remaining":      len(h.backup.List()),
	})
}

// DELETE /api/backup/all — 清空全部本地快照，并同步删除 S3 上的同名副本
// （仅当已开启 S3 推送；桶内的其他对象不受影响）。
func (h *Handler) deleteAllBackups(w http.ResponseWriter, r *http.Request) {
	deleted, remoteDeleted, err := h.backup.DeleteAll()
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]interface{}{
		"deleted":        deleted,
		"remote_deleted": remoteDeleted,
		"remaining":      0,
	})
}

// POST /api/backup/restore-from {"file": ...} — 从已有快照恢复。
// json/zip 走导入通道在线恢复；.db 快照无法热恢复，提示停机换文件。
func (h *Handler) restoreFromBackup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		File string `json:"file"`
		// 只预览不落库（默认 false）；也可用 ?dry_run=1。
		DryRun *bool `json:"dry_run"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	dry := wantsDryRun(r) || (req.DryRun != nil && *req.DryRun)
	if err := backup.ValidateName(req.File); err != nil {
		jsonErr(w, 400, err.Error())
		return
	}

	switch filepath.Ext(req.File) {
	case ".db":
		jsonErr(w, 400, ".db 快照无法在服务运行时恢复：请下线服务后用该文件替换数据库文件，或改用 json/zip 快照在线恢复")
		return
	case ".json", ".zip":
	default:
		jsonErr(w, 400, "unsupported backup file")
		return
	}

	data, err := h.backup.Read(req.File)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}

	h.withImportLock(w, func() {
		if filepath.Ext(req.File) == ".zip" {
			zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				jsonErr(w, 400, "备份文件损坏或不是有效的 zip 压缩包")
				return
			}
			h.importZipArchive(w, zr, dry)
			return
		}
		var export models.ExportData
		if err := json.Unmarshal(data, &export); err != nil {
			jsonErr(w, 400, "备份文件不是合法的 JSON 导出文件")
			return
		}
		if dry {
			result, err := h.db.PreviewImport(&export)
			if err != nil {
				jsonInternalErr(w, err)
				return
			}
			jsonResp(w, 200, importResponse(result, 0, 0))
			return
		}
		result, err := h.db.ImportData(&export)
		if err != nil {
			jsonInternalErr(w, err)
			return
		}
		jsonResp(w, 200, map[string]interface{}{
			"message":    "restore completed",
			"records":    result.Records,
			"categories": result.Categories,
		})
	})
}

func (h *Handler) updateSettings(w http.ResponseWriter, r *http.Request) {
	var req config.SettingsUpdate
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	h.cfg.Update(&req)
	if err := h.cfg.SaveToFile(filepath.Join(h.cfg.DBPath, "..", "settings.json")); err != nil {
		// 内存里已经生效，落盘失败说明下次启动会回到旧设置——如实告诉前端，
		// 别让它显示"已保存"。
		jsonInternalErr(w, fmt.Errorf("settings applied but failed to persist: %w", err))
		return
	}
	// 备份间隔可能变了：让调度器重算下次运行时间
	h.backup.Reschedule()
	jsonResp(w, 200, h.cfg.GetSettingsResponse())
}

// effectiveS3Settings merges the S3 fields submitted by the client with the
// currently-saved config. The merge rules differ per field kind:
//   - Endpoint/Bucket/Region/PublicURL: a non-empty body value overrides saved;
//     an empty body value means "not provided" and falls back to saved.
//   - AccessKey/SecretKey: a non-empty, non-masked body value overrides saved
//     (the user typed a new key); an empty body value falls back to saved; a
//     masked value (suffix "****", echoed from GET) is ignored so the real saved
//     secret is kept. An empty body field must NOT inherit the saved secret —
//     otherwise a user who never configured creds and tests before typing the
//     key would see a false positive.
func effectiveS3Settings(saved, req config.S3Settings) config.S3Settings {
	out := saved
	if req.Endpoint != "" {
		out.Endpoint = req.Endpoint
	}
	if req.Bucket != "" {
		out.Bucket = req.Bucket
	}
	if req.Region != "" {
		out.Region = req.Region
	}
	if req.PublicURL != "" {
		out.PublicURL = req.PublicURL
	}
	if req.AccessKey != "" && !strings.HasSuffix(req.AccessKey, "****") {
		out.AccessKey = req.AccessKey
	}
	// Secret: empty body => no override (so a never-saved secret stays empty and
	// the test correctly reports "incomplete"). Masked => keep saved. Plain => use.
	if req.SecretKey != "" && !strings.HasSuffix(req.SecretKey, "****") {
		out.SecretKey = req.SecretKey
	}
	return out
}

// POST /api/settings/test-s3 — probe the (merged) S3 config with a real
// put+delete of a tiny marker object. Returns {ok:bool, error?:string}.
// Intentionally does NOT persist anything.
//
// The body uses the same s3_* field names as PUT /api/settings (config.S3Settings
// has no JSON tags, so it cannot be decoded directly from that payload). Masked
// values (suffix "****") and empties fall back to the saved config.
type s3TestRequest struct {
	Endpoint  string `json:"s3_endpoint"`
	Bucket    string `json:"s3_bucket"`
	Region    string `json:"s3_region"`
	AccessKey string `json:"s3_access_key"`
	SecretKey string `json:"s3_secret_key"`
	PublicURL string `json:"s3_public_url"`
}

func (h *Handler) testS3Connection(w http.ResponseWriter, r *http.Request) {
	var req s3TestRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "invalid request body")
		return
	}
	eff := effectiveS3Settings(h.cfg.GetS3Settings(), config.S3Settings{
		Endpoint:  req.Endpoint,
		Bucket:    req.Bucket,
		Region:    req.Region,
		AccessKey: req.AccessKey,
		SecretKey: req.SecretKey,
		PublicURL: req.PublicURL,
	})
	if eff.Bucket == "" || eff.AccessKey == "" || eff.SecretKey == "" {
		jsonResp(w, 200, map[string]interface{}{
			"ok":    false,
			"error": "S3 未配置完整：需要 Bucket、Access Key、Secret Key（以及 Endpoint 或 Region）",
		})
		return
	}
	st := storage.NewS3StorageFromSettings(eff, h.cfg.GetImageFormat)
	if err := st.TestConnection(r.Context()); err != nil {
		jsonResp(w, 200, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	jsonResp(w, 200, map[string]interface{}{"ok": true})
}

func (h *Handler) uploadFile(w http.ResponseWriter, r *http.Request) {
	storageType, allowLocal := h.cfg.GetStorageMode()
	if !allowLocal && storageType != "s3" {
		jsonErr(w, 403, "local storage is disabled")
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		jsonBadForm(w, err)
		return
	}
	_, header, err := r.FormFile("file")
	if err != nil {
		jsonErr(w, 400, "no file provided")
		return
	}

	if header.Size > 8<<20 {
		jsonErr(w, 400, "file too large, max 8MB")
		return
	}

	key, thumb, created, err := h.storage.SaveUpload(header)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, map[string]interface{}{
		"key":     key,
		"thumb":   thumb,
		"created": created,
	})
}

func (h *Handler) exportRecords(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("format") == "zip" {
		h.exportZIP(w, r)
		return
	}
	filename := fmt.Sprintf("mujian_export_%s.json", time.Now().Format("20060102"))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))
	if err := h.writeExportJSON(w); err != nil {
		jsonInternalErr(w, err)
	}
}

// writeExportJSON streams the full export payload (records + categories +
// meta) as indented JSON. Shared by the download endpoint and the auto-backup
// exporter, so neither keeps the whole payload in memory.
func (h *Handler) writeExportJSON(w io.Writer) error {
	data, err := h.db.Export()
	if err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(data)
}

// exportZIP downloads the converted-format archive: data.json + binary
// covers/ (read from the uploads dir), ready to be re-imported directly.
func (h *Handler) exportZIP(w http.ResponseWriter, r *http.Request) {
	filename := fmt.Sprintf("mujian_export_%s.zip", time.Now().Format("20060102"))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))
	if err := h.writeExportZIP(w); err != nil {
		jsonInternalErr(w, err)
	}
}

// writeExportZIP streams the data.json + covers/ archive into w. Shared by
// the download endpoint and the auto-backup exporter, so covers are copied
// straight from disk into the zip entry instead of buffered whole.
func (h *Handler) writeExportZIP(w io.Writer) error {
	data, err := h.db.Export()
	if err != nil {
		return err
	}

	zw := zip.NewWriter(w)
	entry, err := zw.Create("data.json")
	if err != nil {
		return fmt.Errorf("failed to write data.json: %w", err)
	}
	enc := json.NewEncoder(entry)
	enc.SetIndent("", "  ")
	if err := enc.Encode(data); err != nil {
		return fmt.Errorf("failed to write data.json: %w", err)
	}

	uploadRoot := filepath.Clean(h.cfg.UploadDir)
	seen := map[string]bool{}
	for _, rec := range data.Records {
		if rec.CoverFile == "" {
			continue
		}
		name := filepath.Base(rec.CoverFile)
		if name == "." || seen[name] {
			continue
		}
		path := filepath.Clean(filepath.Join(uploadRoot, rec.CoverFile))
		if path != uploadRoot && !strings.HasPrefix(path, uploadRoot+string(filepath.Separator)) {
			continue // path traversal guard
		}
		src, err := os.Open(path)
		if err != nil {
			continue
		}
		dst, err := zw.Create("covers/" + name)
		if err != nil {
			src.Close()
			return fmt.Errorf("failed to write cover: %w", err)
		}
		if _, err := io.Copy(dst, src); err != nil {
			src.Close()
			return fmt.Errorf("failed to write cover: %w", err)
		}
		src.Close()
		seen[name] = true
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("failed to finalize zip: %w", err)
	}
	return nil
}

func (h *Handler) backupRestore(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		jsonBadForm(w, err)
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		jsonErr(w, 400, "no file provided")
		return
	}
	defer file.Close()

	var data models.ExportData
	if err := json.NewDecoder(file).Decode(&data); err != nil {
		jsonErr(w, 400, "备份文件不是合法的 JSON 导出文件")
		return
	}

	h.withImportLock(w, func() {
		if wantsDryRun(r) {
			result, err := h.db.PreviewImport(&data)
			if err != nil {
				jsonInternalErr(w, err)
				return
			}
			jsonResp(w, 200, importResponse(result, 0, 0))
			return
		}
		result, err := h.db.ImportData(&data)
		if err != nil {
			jsonInternalErr(w, err)
			return
		}
		jsonResp(w, 200, map[string]interface{}{
			"message":    "restore completed",
			"records":    result.Records,
			"categories": result.Categories,
		})
	})
}
