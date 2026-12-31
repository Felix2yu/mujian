package handlers

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"compress/zlib"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mujian/internal/db"
	"mujian/internal/models"
	"mujian/internal/storage"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// importMu serializes imports/restores. A single import already holds the
// SQLite write lock for its whole transaction; a second concurrent import used
// to fail with SQLITE_BUSY after a confusing wait (or worse, both raced).
// Rejecting overlaps with an explicit 409 turns that into a clear message.
var importMu sync.Mutex

// importRecords ingests:
//  1. a plain data.json file (already-converted export), or
//  2. the original 记录现场 export archive JI_LU_XIAN_CHANG.android.zip
//     (contains JI_LU_XIAN_CHANG.android, a zlib/raw-deflate JSON, plus
//     covers/<uuid> files that are base64-encoded images), or
//  3. a zip containing data.json + covers/ (converted layout).
//
// Records/categories/meta are upserted; covers are decoded to binary and
// written into <UploadDir>/covers/, with each record's coverFile derived from
// the cover UUID when it is absent.
func (h *Handler) importRecords(w http.ResponseWriter, r *http.Request) {
	// maxMemory only bounds the in-RAM portion; the rest spills to disk. The
	// total request size is capped by bodyLimitMiddleware (640MB).
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		jsonBadForm(w, err)
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		jsonErr(w, 400, "no file provided")
		return
	}
	defer file.Close()

	name := strings.ToLower(header.Filename)
	// ?dry_run=1 只解析与校验，回报 新增/覆盖/跳过 与拒收明细，不落库。
	dry := wantsDryRun(r)
	switch {
	case strings.HasSuffix(name, ".json"):
		h.withImportLock(w, func() { h.importJSON(w, file, dry) })
	case strings.HasSuffix(name, ".zip"):
		h.withImportLock(w, func() { h.importZIP(w, file, dry) })
	default:
		jsonErr(w, 400, "仅支持 .json 文件或「记录现场」导出的 .zip 压缩包（JI_LU_XIAN_CHANG.android.zip）")
	}
}

// withImportLock runs fn while holding the process-wide import mutex. If
// another import is already running it responds 409 instead of queueing (the
// client should not upload a large file just to be told to wait).
func (h *Handler) withImportLock(w http.ResponseWriter, fn func()) {
	if !importMu.TryLock() {
		jsonErr(w, 409, "已有另一个导入正在进行，请等待其完成后再试")
		return
	}
	defer importMu.Unlock()
	fn()
}

// importResponse builds the JSON payload shared by real imports and previews.
func importResponse(result *db.ImportResult, coversImported, coversMissing int) map[string]interface{} {
	msg := "import completed"
	if result.DryRun {
		msg = "import preview"
	}
	return map[string]interface{}{
		"message":         msg,
		"dry_run":         result.DryRun,
		"records":         result.Records,
		"categories":      result.Categories,
		"new_records":     result.NewRecords,
		"updated_records": result.UpdatedRecords,
		"skipped":         result.Skipped,
		"issues":          result.Issues,
		"warnings":        result.Warnings,
		"covers_imported": coversImported,
		"covers_missing":  coversMissing,
	}
}

// importJSON: plain data.json, no covers included.
func (h *Handler) importJSON(w http.ResponseWriter, file io.Reader, dryRun bool) {
	raw, err := io.ReadAll(file)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	data, err := parseImport(raw)
	if err != nil {
		jsonErr(w, 400, "导出文件解析失败，请检查是否为有效的 JSON 导出文件")
		return
	}
	if len(data.Records) == 0 && len(data.Categories) == 0 {
		jsonErr(w, 400, "no records or categories found in file")
		return
	}

	if dryRun {
		result, err := h.db.PreviewImport(data)
		if err != nil {
			jsonInternalErr(w, err)
			return
		}
		jsonResp(w, 200, importResponse(result, 0, 0))
		return
	}

	result, err := h.db.ImportData(data)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	jsonResp(w, 200, importResponse(result, 0, 0))
}

// importZIP: the 记录现场 export archive. Locates the data file
// (JI_LU_XIAN_CHANG.android, raw-deflate/zlib JSON; or data.json), imports the
// records, and decodes/copies cover files into <UploadDir>/covers/.
func (h *Handler) importZIP(w http.ResponseWriter, file io.Reader, dryRun bool) {
	// 落盘到临时文件再 zip.OpenReader：不再把整个压缩包（可达数百 MB）
	// 读入内存；zip 目录解析只依赖 ReadAt/Size，不会保留压缩数据本身。
	tmp, err := os.CreateTemp("", "mujian-import-*.zip")
	if err != nil {
		jsonInternalErr(w, err)
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := io.Copy(tmp, file); err != nil {
		tmp.Close()
		jsonInternalErr(w, err)
		return
	}
	if err := tmp.Close(); err != nil {
		jsonInternalErr(w, err)
		return
	}
	zr, err := zip.OpenReader(tmpName)
	if err != nil {
		jsonErr(w, 400, "压缩包损坏或不是有效的 zip 文件")
		return
	}
	defer zr.Close()
	h.importZipArchive(w, &zr.Reader, dryRun)
}

// importZipArchive detects the data file inside zr (记录现场 or converted
// layout), imports it and materializes covers. Shared by the upload import
// endpoint and restore-from-backup.
func (h *Handler) importZipArchive(w http.ResponseWriter, zr *zip.Reader, dryRun bool) {
	var data models.ExportData
	switch entry := findZipBySuffix(zr, "ji_lu_xian_chang.android"); {
	case entry != nil:
		if err := readDecompressedJSON(entry, &data); err != nil {
			jsonErr(w, 400, "压缩包内的数据文件解析失败，请检查文件是否完整")
			return
		}
	case findZipBySuffix(zr, "data.json") != nil:
		if err := readZipJSON(findZipBySuffix(zr, "data.json"), &data); err != nil {
			jsonErr(w, 400, "压缩包内的数据文件解析失败，请检查文件是否完整")
			return
		}
	default:
		jsonErr(w, 400, "压缩包内未找到 JI_LU_XIAN_CHANG.android 或 data.json")
		return
	}

	if len(data.Records) == 0 && len(data.Categories) == 0 {
		jsonErr(w, 400, "no records or categories found in data file")
		return
	}

	// extract covers first so each record's coverFile is derived before
	// upsert; storage is content-addressed (auto-dedupe by hash). Only the
	// cheap decode+store runs here; re-encoding and thumbnails continue in
	// the background after the response.
	if dryRun {
		// 预览不写文件、不落库：只统计压缩包内的封面数量。
		result, err := h.db.PreviewImport(&data)
		if err != nil {
			jsonInternalErr(w, err)
			return
		}
		// found = 压缩包中能匹配到的封面数（预览语义：将导入这么多张），
		// 不能沿用真实导入的 0，否则预览永远显示「封面 0 张」。
		found, missing := h.countZipCovers(zr, data.Records)
		jsonResp(w, 200, importResponse(result, found, missing))
		return
	}

	keys, missing := h.extractCovers(zr, data.Records)

	result, err := h.db.ImportData(&data)
	if err != nil {
		jsonInternalErr(w, err)
		return
	}

	format := h.cfg.GetImageFormat()
	if !isSupportedImageFormat(format) {
		format = "avif"
	}
	h.processCoversInBackground(keys, format)

	jsonResp(w, 200, importResponse(result, len(keys), missing))
}

// ---------- locating & parsing the data file ----------

func findZipBySuffix(zr *zip.Reader, suffix string) *zip.File {
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if strings.HasSuffix(strings.ToLower(f.Name), suffix) {
			return f
		}
	}
	return nil
}

func readZipJSON(f *zip.File, out *models.ExportData) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	return json.NewDecoder(rc).Decode(out)
}

// readDecompressedJSON inflates JI_LU_XIAN_CHANG.android. 记录现场 uses a raw
// deflate stream ("raw-inflate"), so we try flate first, then zlib. 两种格式都
// 按流解码：解压读器直接接到 JSON decoder，不再先整读压缩数据、再整份解压
// 到内存校验，最后再反序列化（原先同时存在三份数据）。
func readDecompressedJSON(f *zip.File, out *models.ExportData) error {
	var lastErr error
	for _, raw := range []bool{true, false} {
		parsed, err := readInflatedJSON(f, raw)
		if err == nil {
			*out = *parsed
			return nil
		}
		lastErr = err
	}
	return fmt.Errorf("inflate failed: %w", lastErr)
}

// readInflatedJSON opens f and decodes its inflate(zlib) stream as export JSON.
func readInflatedJSON(f *zip.File, raw bool) (*models.ExportData, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var r io.Reader
	if raw {
		fr := flate.NewReader(rc)
		defer fr.Close()
		r = fr
	} else {
		zr, err := zlib.NewReader(rc)
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		r = zr
	}
	return parseImportReader(r)
}

// importBundle captures both the mujian export layout (records/categories) and
// the original 记录现场 JI_LU_XIAN_CHANG layout (active/customCategory), whose
// top-level array keys differ. Categories are linked to records by
// customCategoryId, which we resolve into the categoryName field.
type importBundle struct {
	models.ExportData
	Active         []models.Record   `json:"active"`
	CustomCategory []models.Category `json:"customCategory"`
}

// parseImport decodes an export file into the canonical ExportData. It accepts
// both the mujian data.json layout and the 记录现场 JI_LU_XIAN_CHANG.android
// layout, and fills each record's categoryName from its customCategoryId.
func parseImport(raw []byte) (*models.ExportData, error) {
	if !json.Valid(raw) {
		return nil, fmt.Errorf("invalid JSON")
	}
	return parseImportReader(bytes.NewReader(raw))
}

// parseImportReader is parseImport over a stream, so large exports can be
// decoded directly from a decompressing reader without a full raw copy.
func parseImportReader(r io.Reader) (*models.ExportData, error) {
	var b importBundle
	dec := json.NewDecoder(r)
	if err := dec.Decode(&b); err != nil {
		return nil, err
	}
	// 与原 json.Valid 一致：拒绝 JSON 值之后的多余数据。
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("invalid JSON: trailing data")
	}
	res := &models.ExportData{
		Source:       b.Source,
		ExportedAt:   b.ExportedAt,
		RecordCount:  b.RecordCount,
		CoverMissing: b.CoverMissing,
		CoverDir:     b.CoverDir,
		CoverNote:    b.CoverNote,
		Meta:         b.Meta,
		Records:      b.Records,
		Categories:   b.Categories,
	}
	if len(res.Records) == 0 {
		res.Records = b.Active
	}
	if len(res.Categories) == 0 {
		res.Categories = b.CustomCategory
	}
	if len(res.Categories) > 0 {
		nameOf := make(map[string]string, len(res.Categories))
		for _, c := range res.Categories {
			nameOf[c.ID] = c.Name
		}
		for i := range res.Records {
			if res.Records[i].CategoryName == "" && res.Records[i].CustomCategoryID != "" {
				if n, ok := nameOf[res.Records[i].CustomCategoryID]; ok {
					res.Records[i].CategoryName = n
				}
			}
			// 记录现场只给出 unix date，不给 dateText；列表/地图页依赖
			// dateText 显示日期，缺失时从 date 推导（本地时区，与前端 formatDate 一致）。
			if res.Records[i].DateText == "" && res.Records[i].Date != 0 {
				res.Records[i].DateText = time.Unix(res.Records[i].Date, 0).Format("2006-01-02 15:04:05")
			}
		}
	}
	return res, nil
}

// ---------- covers ----------

type zipIndex struct {
	byName map[string]*zip.File // exact basename, lowercased
	byBase map[string]*zip.File // basename without extension, lowercased
}

func buildZipIndex(zr *zip.Reader) *zipIndex {
	idx := &zipIndex{byName: map[string]*zip.File{}, byBase: map[string]*zip.File{}}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		base := filepath.Base(f.Name)
		idx.byName[strings.ToLower(base)] = f
		idx.byBase[strings.ToLower(stripExt(base))] = f
	}
	return idx
}

func stripExt(name string) string {
	if i := strings.LastIndex(name, "."); i > 0 {
		return name[:i]
	}
	return name
}

// lookupCoverEntry finds the zip entry holding a record's cover image, matching
// on the full base name first and then on the extension-stripped base. Returns
// nil when the archive does not carry that cover.
func lookupCoverEntry(idx *zipIndex, rec *models.Record) *zip.File {
	if rec.CoverFile != "" {
		base := filepath.Base(rec.CoverFile)
		if e := idx.byName[strings.ToLower(base)]; e != nil {
			return e
		}
		return idx.byBase[strings.ToLower(stripExt(base))]
	}
	key := strings.ToLower(rec.Cover)
	if e := idx.byBase[key]; e != nil {
		return e
	}
	return idx.byName[key]
}

// countZipCovers reports how many covers a 记录现场 archive would contribute and
// how many referenced covers are absent, without decoding or writing anything.
// Used by the ?dry_run=1 import preview.
func (h *Handler) countZipCovers(zr *zip.Reader, records []models.Record) (found, missing int) {
	idx := buildZipIndex(zr)
	for i := range records {
		rec := &records[i]
		if rec.CoverFile == "" && rec.Cover == "" {
			continue
		}
		if lookupCoverEntry(idx, rec) == nil {
			missing++
			continue
		}
		found++
	}
	return found, missing
}

// extractCovers materializes each record's cover from the zip (decoding
// base64 when needed), stores it content-addressed via storage (auto-dedupe
// by hash), derives coverFile, and registers cover metadata. It deliberately
// does NOT re-encode to the preferred format or build thumbnails: both are
// CPU-heavy per cover and used to block the import response for minutes on
// large libraries. That work is deferred to processCoversInBackground after
// the response is sent. Returns the stored cover keys and the missing count.
func (h *Handler) extractCovers(zr *zip.Reader, records []models.Record) ([]string, int) {
	idx := buildZipIndex(zr)
	var imported []string
	missing := 0

	for i := range records {
		rec := &records[i]
		if rec.CoverFile == "" && rec.Cover == "" {
			continue
		}

		entry := lookupCoverEntry(idx, rec)
		if entry == nil {
			missing++
			continue
		}

		data, _, err := materializeCover(entry)
		if err != nil {
			missing++
			continue
		}

		// Store the original bytes as-is; magic() has already verified the
		// format is one we support. Re-encoding to the user's preferred
		// format happens in the background (convertOneCover skips files that
		// are already in the target format, so this stays cheap).
		ext, ok := magic(data)
		if !ok {
			missing++
			continue
		}
		key, _, err := h.storage.SaveCoverBytes(data, ext)
		if err != nil {
			missing++
			continue
		}
		rec.CoverFile = key
		h.saveCoverMeta(storage.HashBytes(data), key, ext, int64(len(data)))
		imported = append(imported, key)
	}
	return imported, missing
}

// processCoversInBackground re-encodes freshly imported covers to the user's
// preferred image format and builds their thumbnails AFTER the import response
// has been sent — the inline version of this work blocked imports for minutes.
// Runs under coverMu so it cannot interleave with merge/cleanup/batch-convert.
// A concurrent new import is still allowed (content-addressed writes dedupe,
// repointing is idempotent). Best-effort by design: failures are logged and
// leave valid original files behind; "regenerate thumbs" / "batch convert"
// can redo any stragglers later.
// bgCoverWG tracks in-flight background cover processing so tests can wait
// for the goroutines to finish (and stop touching their temp dirs) instead of
// racing them.
var bgCoverWG sync.WaitGroup

func (h *Handler) processCoversInBackground(keys []string, format string) {
	if len(keys) == 0 {
		return
	}
	bgCoverWG.Add(1)
	go func() {
		defer bgCoverWG.Done()
		defer func() {
			if p := recover(); p != nil {
				slog.Error("background cover processing panic", "panic", p)
			}
		}()
		coverMu.Lock()
		defer coverMu.Unlock()

		res := batchConvertResult{}
		for _, k := range keys {
			if _, err := h.convertOneCover(k, format, &res); err != nil {
				slog.Warn("background cover conversion failed", "key", k, "err", err)
			}
		}
		slog.Info("background cover processing done",
			"covers", len(keys), "converted", res.Converted, "skipped", res.Skipped, "freed", res.Freed)
	}()
}

// materializeCover returns binary image bytes, transparently handling both
// binary files (converted exports) and base64-encoded files (the original
// JI_LU_XIAN_CHANG covers/).
func materializeCover(f *zip.File) ([]byte, string, error) {
	// 单张封面读取上限：异常/恶意压缩包里的超大条目不应整读进内存。
	const maxCoverBytes = 32 << 20
	if f.UncompressedSize64 > maxCoverBytes {
		return nil, "", fmt.Errorf("cover entry too large: %d bytes", f.UncompressedSize64)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, "", err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, maxCoverBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(b) > maxCoverBytes {
		return nil, "", fmt.Errorf("cover entry exceeds %d bytes", maxCoverBytes)
	}

	if ext, ok := magic(b); ok {
		return b, ext, nil
	}

	// base64 text: strip data-uri prefix and whitespace, then decode
	s := strings.TrimSpace(string(b))
	if i := strings.Index(s, ","); i >= 0 && strings.HasPrefix(s, "data:") {
		s = s[i+1:]
	}
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
	if dec, err := base64.StdEncoding.DecodeString(s); err == nil {
		if ext, ok := magic(dec); ok {
			return dec, ext, nil
		}
	}
	return nil, "", fmt.Errorf("unsupported cover format")
}

// magic returns the canonical extension for supported image bytes. It defers
// to storage.DetectImageFormat so the accepted set (jpeg/png/webp/avif) stays
// in lockstep with the storage layer — mujian exports store covers as AVIF,
// and before AVIF was recognized here every re-imported cover fell into the
// base64 branch, failed, and was silently counted as missing.
func magic(b []byte) (string, bool) {
	switch storage.DetectImageFormat(b) {
	case "jpeg":
		return ".jpg", true
	case "png":
		return ".png", true
	case "webp":
		return ".webp", true
	case "avif":
		return ".avif", true
	default:
		return "", false
	}
}
