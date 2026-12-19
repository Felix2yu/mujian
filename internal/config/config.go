package config

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"mujian/internal/huozhi"
	"mujian/internal/models"
)

type Config struct {
	AllowLocalStorage bool   `json:"-"`
	DBPath            string `json:"-"`
	UploadDir         string `json:"-"`
	Port              string `json:"-"`
	Timezone          string `json:"-"`
	// AuthToken enables optional bearer-token auth for /api and /mcp when
	// non-empty. It is read via AuthTokenValue() (RLock'd) and never echoed
	// back by GetSettingsResponse.
	AuthToken string `json:"-"`
	// BackupIntervalHours: 0 = 自动备份关闭；BackupKeep: 快照保留份数；
	// BackupFormat: db（VACUUM 快照）| json（data.json）| zip（data.json+封面）；
	// BackupRemote: 备份成功后推送到 S3。
	BackupIntervalHours int    `json:"-"`
	BackupKeep          int    `json:"-"`
	BackupFormat        string `json:"-"`
	BackupRemote        bool   `json:"-"`
	Theme               string `json:"theme"`
	StorageType         string `json:"storage_type"`
	ImageFormat         string `json:"image_format"` // avif | webp | jpeg
	S3Endpoint          string `json:"s3_endpoint"`
	S3Bucket            string `json:"s3_bucket"`
	S3Region            string `json:"s3_region"`
	S3AccessKey         string `json:"s3_access_key"`
	S3SecretKey         string `json:"s3_secret_key"`
	S3PublicURL         string `json:"s3_public_url"`
	ShowFriends         bool   `json:"show_friends"`
	ShowPayPrice        bool   `json:"show_pay_price"`
	ShowOtherCost       bool   `json:"show_other_cost"`
	MultiCurrency       bool   `json:"multi_currency"`
	// CostEnabledFields 是逗号分隔的费用补全参与字段列表（如 "price"
	// 或 "price,pay_price,other_cost"）。它只控制「费用补全」待确认清单
	// 纳入哪些字段，不影响这些列本身的存在与展示。M7：默认仅 "price"，
	// 避免 pay_price/other_cost 全库为 0 时一次性涌入数百条无效待办。
	CostEnabledFields string `json:"cost_enabled_fields"`
	DefaultStartTime  string `json:"default_start_time"`
	// CalDAV 任务提醒（VTODO VALARM）触发策略：
	//   - ReminderMode = "hours_before"：演出开始前 ReminderBeforeHours 小时触发（默认 12）
	//   - ReminderMode = "same_day"：演出当天统一在 ReminderDailyHour:ReminderDailyMinute 触发
	ReminderMode        string `json:"-"`
	ReminderBeforeHours int    `json:"-"`
	ReminderDailyHour   int    `json:"-"`
	ReminderDailyMinute int    `json:"-"`
	// AI 填写：调用 OpenAI 兼容的 Chat Completions 接口，从粘贴文本提取演出字段。
	// 密钥仅存于服务端，不回显明文。
	AIEnabled bool   `json:"-"`
	AIBaseURL string `json:"-"`
	AIAPIKey  string `json:"-"`
	AIModel   string `json:"-"`
	// 货殖（huozhi）账单关联：可选的外部记账站点集成。启用后，演出记录可绑定
	// 货殖账单 ID，详情页展示账单合计（优先级高于内建费用字段）。
	// API Key 仅存于服务端，不回显明文。
	HuozhiEnabled bool   `json:"-"`
	HuozhiDomain  string `json:"-"`
	HuozhiAPIKey  string `json:"-"`
	// HuozhiBillPath 是货殖账单网页地址模板中的路径部分，"{id}" 会被替换为
	// 账单 ID。默认 "/bills/{id}"。
	HuozhiBillPath string `json:"-"`
	// HuozhiTicketCategories 是逗号分隔的分类关键词，匹配则归为「门票实付」，
	// 否则（交通/酒店等）归为「其他开销」。默认取 huozhi.DefaultTicketCategories。
	HuozhiTicketCategories string `json:"-"`
	mu                     sync.RWMutex
}

var (
	global *Config
)

func Load() *Config {
	loc := loadTimezone(getEnv("TZ", "Asia/Shanghai"))
	global = &Config{
		AllowLocalStorage:      getEnv("ALLOW_LOCAL_STORAGE", "true") != "false",
		DBPath:                 getEnv("DB_PATH", "./data/mujian.db"),
		UploadDir:              getEnv("UPLOAD_DIR", "./data/uploads"),
		Port:                   getEnv("PORT", "8080"),
		Timezone:               loc.String(),
		AuthToken:              getLegacyEnv("AUTH_TOKEN", "MJ_AUTH_TOKEN"),
		BackupIntervalHours:    getEnvInt("BACKUP_INTERVAL_HOURS", 0),
		BackupKeep:             getEnvInt("BACKUP_KEEP", 10),
		BackupFormat:           getEnv("BACKUP_FORMAT", "db"),
		BackupRemote:           getEnv("BACKUP_REMOTE", "") == "true",
		Theme:                  getEnv("THEME", "auto"),
		StorageType:            getEnv("STORAGE_TYPE", "local"),
		ImageFormat:            getEnv("IMAGE_FORMAT", "avif"),
		S3Endpoint:             getEnv("S3_ENDPOINT", ""),
		S3Bucket:               getEnv("S3_BUCKET", ""),
		S3Region:               getEnv("S3_REGION", "us-east-1"),
		S3AccessKey:            getEnv("S3_ACCESS_KEY", ""),
		S3SecretKey:            getEnv("S3_SECRET_KEY", ""),
		S3PublicURL:            getEnv("S3_PUBLIC_URL", ""),
		ShowFriends:            true,
		ShowPayPrice:           true,
		ShowOtherCost:          true,
		MultiCurrency:          true,
		CostEnabledFields:      "price",
		DefaultStartTime:       "19:30",
		ReminderMode:           getEnv("REMINDER_MODE", "hours_before"),
		ReminderBeforeHours:    getEnvInt("REMINDER_BEFORE_HOURS", 12),
		ReminderDailyHour:      getEnvInt("REMINDER_DAILY_HOUR", 10),
		ReminderDailyMinute:    getEnvInt("REMINDER_DAILY_MINUTE", 0),
		AIEnabled:              false,
		AIBaseURL:              "https://api.openai.com/v1",
		AIAPIKey:               "",
		AIModel:                "",
		HuozhiEnabled:          getEnv("HUOZHI_ENABLED", "") == "true",
		HuozhiDomain:           getEnv("HUOZHI_DOMAIN", ""),
		HuozhiAPIKey:           getEnv("HUOZHI_API_KEY", ""),
		HuozhiBillPath:         getEnv("HUOZHI_BILL_PATH", "/bills/{id}"),
		HuozhiTicketCategories: getEnv("HUOZHI_TICKET_CATEGORIES", huozhi.DefaultTicketCategories),
	}
	return global
}

func (c *Config) Location() *time.Location {
	return loadTimezone(c.Timezone)
}

func loadTimezone(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	return loc
}

func Get() *Config {
	return global
}

func (c *Config) Update(s *SettingsUpdate) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if s.Theme != nil {
		c.Theme = *s.Theme
	}
	if s.StorageType != nil {
		if *s.StorageType == "s3" || c.AllowLocalStorage {
			c.StorageType = *s.StorageType
		}
	}
	if s.ImageFormat != nil {
		c.ImageFormat = *s.ImageFormat
	}
	if s.S3Endpoint != nil {
		c.S3Endpoint = *s.S3Endpoint
	}
	if s.S3Bucket != nil {
		c.S3Bucket = *s.S3Bucket
	}
	if s.S3Region != nil {
		c.S3Region = *s.S3Region
	}
	if s.S3AccessKey != nil {
		// GET /api/settings masks this value; a client echoing the masked
		// value back must not overwrite the real key.
		if !strings.HasSuffix(*s.S3AccessKey, "****") {
			c.S3AccessKey = *s.S3AccessKey
		}
	}
	if s.S3SecretKey != nil {
		// GET /api/settings masks the secret (e.g. "sk12****"); a client that
		// echoes the masked value back must not overwrite the real key.
		if !strings.HasSuffix(*s.S3SecretKey, "****") {
			c.S3SecretKey = *s.S3SecretKey
		}
	}
	if s.S3PublicURL != nil {
		c.S3PublicURL = *s.S3PublicURL
	}
	if s.ShowFriends != nil {
		c.ShowFriends = *s.ShowFriends
	}
	if s.ShowPayPrice != nil {
		c.ShowPayPrice = *s.ShowPayPrice
	}
	if s.ShowOtherCost != nil {
		c.ShowOtherCost = *s.ShowOtherCost
	}
	if s.MultiCurrency != nil {
		c.MultiCurrency = *s.MultiCurrency
	}
	if s.CostEnabledFields != nil {
		c.CostEnabledFields = normalizeCostFields(*s.CostEnabledFields)
	}
	if s.ReminderMode != nil {
		switch *s.ReminderMode {
		case "hours_before", "same_day":
			c.ReminderMode = *s.ReminderMode
		}
	}
	if s.ReminderBeforeHours != nil {
		v := *s.ReminderBeforeHours
		if v < 0 {
			v = 0
		}
		if v > 72 {
			v = 72
		}
		c.ReminderBeforeHours = v
	}
	if s.ReminderDailyHour != nil {
		v := *s.ReminderDailyHour
		if v < 0 {
			v = 0
		}
		if v > 23 {
			v = 23
		}
		c.ReminderDailyHour = v
	}
	if s.ReminderDailyMinute != nil {
		v := *s.ReminderDailyMinute
		if v < 0 {
			v = 0
		}
		if v > 59 {
			v = 59
		}
		c.ReminderDailyMinute = v
	}
	if s.DefaultStartTime != nil {
		c.DefaultStartTime = *s.DefaultStartTime
	}
	if s.AIEnabled != nil {
		c.AIEnabled = *s.AIEnabled
	}
	if s.AIBaseURL != nil {
		c.AIBaseURL = *s.AIBaseURL
	}
	if s.AIModel != nil {
		c.AIModel = *s.AIModel
	}
	if s.AIAPIKey != nil {
		// GET /api/settings masks this value; a client echoing the masked
		// value back must not overwrite the real key.
		if !strings.HasSuffix(*s.AIAPIKey, "****") {
			c.AIAPIKey = *s.AIAPIKey
		}
	}
	if s.HuozhiEnabled != nil {
		c.HuozhiEnabled = *s.HuozhiEnabled
	}
	if s.HuozhiDomain != nil {
		c.HuozhiDomain = normalizeHuozhiDomain(*s.HuozhiDomain)
	}
	if s.HuozhiBillPath != nil {
		c.HuozhiBillPath = normalizeBillPath(*s.HuozhiBillPath)
	}
	if s.HuozhiAPIKey != nil {
		// GET /api/settings masks this value; a client echoing the masked
		// value back must not overwrite the real key.
		if !strings.HasSuffix(*s.HuozhiAPIKey, "****") {
			c.HuozhiAPIKey = *s.HuozhiAPIKey
		}
	}
	if s.HuozhiTicketCategories != nil {
		c.HuozhiTicketCategories = strings.TrimSpace(*s.HuozhiTicketCategories)
	}
	if s.AuthToken != nil {
		c.AuthToken = *s.AuthToken
	}
	if s.BackupIntervalHours != nil {
		v := *s.BackupIntervalHours
		if v < 0 {
			v = 0
		}
		c.BackupIntervalHours = v
	}
	if s.BackupKeep != nil {
		v := *s.BackupKeep
		if v < 1 {
			v = 1
		}
		c.BackupKeep = v
	}
	if s.BackupFormat != nil {
		switch *s.BackupFormat {
		case "db", "json", "zip":
			c.BackupFormat = *s.BackupFormat
		}
	}
	if s.BackupRemote != nil {
		c.BackupRemote = *s.BackupRemote
	}
}

type SettingsUpdate struct {
	Theme         *string `json:"theme"`
	StorageType   *string `json:"storage_type"`
	ImageFormat   *string `json:"image_format"`
	S3Endpoint    *string `json:"s3_endpoint"`
	S3Bucket      *string `json:"s3_bucket"`
	S3Region      *string `json:"s3_region"`
	S3AccessKey   *string `json:"s3_access_key"`
	S3SecretKey   *string `json:"s3_secret_key"`
	S3PublicURL   *string `json:"s3_public_url"`
	ShowFriends   *bool   `json:"show_friends"`
	ShowPayPrice  *bool   `json:"show_pay_price"`
	ShowOtherCost *bool   `json:"show_other_cost"`
	MultiCurrency *bool   `json:"multi_currency"`
	// 费用补全参与字段（逗号分隔）：仅这些字段进入待确认清单。
	CostEnabledFields *string `json:"cost_enabled_fields,omitempty"`
	DefaultStartTime  *string `json:"default_start_time"`
	// CalDAV 提醒时机：hours_before=演出开始前 N 小时；same_day=当天统一时刻。
	ReminderMode        *string `json:"reminder_mode,omitempty"`
	ReminderBeforeHours *int    `json:"reminder_before_hours,omitempty"`
	ReminderDailyHour   *int    `json:"reminder_daily_hour,omitempty"`
	ReminderDailyMinute *int    `json:"reminder_daily_minute,omitempty"`
	// AI 填写配置
	AIEnabled *bool   `json:"ai_enabled"`
	AIBaseURL *string `json:"ai_base_url"`
	AIAPIKey  *string `json:"ai_api_key"`
	AIModel   *string `json:"ai_model"`
	// 货殖账单关联
	HuozhiEnabled          *bool   `json:"huozhi_enabled"`
	HuozhiDomain           *string `json:"huozhi_domain"`
	HuozhiAPIKey           *string `json:"huozhi_api_key"`
	HuozhiBillPath         *string `json:"huozhi_bill_path"`
	HuozhiTicketCategories *string `json:"huozhi_ticket_categories"`
	AuthToken              *string `json:"auth_token"`
	// 自动备份：0 = 关闭，单位小时；Keep 为快照保留份数（>=1）。
	BackupIntervalHours *int    `json:"backup_interval_hours,omitempty"`
	BackupKeep          *int    `json:"backup_keep,omitempty"`
	BackupFormat        *string `json:"backup_format,omitempty"`
	BackupRemote        *bool   `json:"backup_remote,omitempty"`
}

// maskSecret masks a credential for GET /api/settings: it never returns the
// full value, and always ends in "****" so Update() can recognize an echoed
// masked value and skip overwriting the real key.
func maskSecret(s string) string {
	if s == "" {
		return ""
	}
	if len(s) > 4 {
		return s[:4] + "****"
	}
	return "****"
}

func (c *Config) GetSettingsResponse() map[string]interface{} {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return map[string]interface{}{
		"theme":                    c.Theme,
		"storage_type":             c.StorageType,
		"image_format":             c.ImageFormat,
		"allow_local_storage":      c.AllowLocalStorage,
		"s3_endpoint":              c.S3Endpoint,
		"s3_bucket":                c.S3Bucket,
		"s3_region":                c.S3Region,
		"s3_access_key":            maskSecret(c.S3AccessKey),
		"s3_secret_key":            maskSecret(c.S3SecretKey),
		"s3_public_url":            c.S3PublicURL,
		"show_friends":             c.ShowFriends,
		"show_pay_price":           c.ShowPayPrice,
		"show_other_cost":          c.ShowOtherCost,
		"multi_currency":           c.MultiCurrency,
		"cost_enabled_fields":      c.CostEnabledFields,
		"default_start_time":       c.DefaultStartTime,
		"reminder_mode":            c.ReminderMode,
		"reminder_before_hours":    c.ReminderBeforeHours,
		"reminder_daily_hour":      c.ReminderDailyHour,
		"reminder_daily_minute":    c.ReminderDailyMinute,
		"ai_enabled":               c.AIEnabled,
		"ai_base_url":              c.AIBaseURL,
		"ai_model":                 c.AIModel,
		"ai_api_key":               maskSecret(c.AIAPIKey),
		"huozhi_enabled":           c.HuozhiEnabled,
		"huozhi_domain":            c.HuozhiDomain,
		"huozhi_api_key":           maskSecret(c.HuozhiAPIKey),
		"huozhi_bill_path":         c.HuozhiBillPath,
		"huozhi_ticket_categories": c.HuozhiTicketCategories,
		"auth_required":            c.AuthToken != "",
		"backup_interval_hours":    c.BackupIntervalHours,
		"backup_keep":              c.BackupKeep,
		"backup_format":            c.BackupFormat,
		"backup_remote":            c.BackupRemote,
	}
}

// ---------- RLock'd accessors for fields mutated by PUT /api/settings ----------
//
// Handlers and the storage layer must read these through the accessors rather
// than touching the fields directly: a settings update running concurrently
// with any request would otherwise be a data race.

// GetImageFormat returns the preferred cover image format (avif/webp/jpeg).
func (c *Config) GetImageFormat() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ImageFormat
}

// GetStorageMode returns the storage backend selection and whether switching
// away from S3 back to local storage is permitted.
func (c *Config) GetStorageMode() (storageType string, allowLocal bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.StorageType, c.AllowLocalStorage
}

// AISettings is a point-in-time snapshot of the AI-fill configuration.
type AISettings struct {
	Enabled bool
	BaseURL string
	APIKey  string
	Model   string
}

// GetAISettings snapshots the AI-fill configuration under the read lock.
func (c *Config) GetAISettings() AISettings {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return AISettings{
		Enabled: c.AIEnabled,
		BaseURL: c.AIBaseURL,
		APIKey:  c.AIAPIKey,
		Model:   c.AIModel,
	}
}

// S3Settings is a point-in-time snapshot of the S3 connection parameters.
type S3Settings struct {
	Endpoint  string
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
	PublicURL string
}

// GetS3Settings snapshots the S3 configuration under the read lock.
func (c *Config) GetS3Settings() S3Settings {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return S3Settings{
		Endpoint:  c.S3Endpoint,
		Bucket:    c.S3Bucket,
		Region:    c.S3Region,
		AccessKey: c.S3AccessKey,
		SecretKey: c.S3SecretKey,
		PublicURL: c.S3PublicURL,
	}
}

// HuozhiSettings is a point-in-time snapshot of the 货殖 integration config.
// It is an alias for huozhi.Settings so handlers can hand it straight to the
// client without a field-by-field conversion.
type HuozhiSettings = huozhi.Settings

// knownCostFields 是费用补全管理的全部字段（白名单）。normalizeCostFields
// 与 GetCostEnabledFields 都只认这些键，外部传入的任意字符串都不会被纳入。
var knownCostFields = map[string]bool{
	models.CostFieldPrice:     true,
	models.CostFieldPayPrice:  true,
	models.CostFieldOtherCost: true,
}

// normalizeCostFields 把逗号分隔的字段串清洗成「去空白、去重、仅保留已知字段、
// 按规范顺序排列」的字符串。空串或清洗后为空都返回空串 —— 语义上表示「不纳入
// 任何字段」，由 GetCostEnabledFields 在运行时补默认 "price"。
func normalizeCostFields(s string) string {
	seen := make(map[string]bool, 3)
	out := make([]string, 0, 3)
	for _, part := range strings.Split(s, ",") {
		f := strings.TrimSpace(part)
		if f == "" || !knownCostFields[f] || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	// 按规范顺序输出，保证序列化稳定、便于测试断言。
	ordered := make([]string, 0, len(out))
	for _, f := range costFieldOrder {
		if seen[f] {
			ordered = append(ordered, f)
		}
	}
	return strings.Join(ordered, ",")
}

// costFieldOrder 是费用补全字段的规范展示顺序。
var costFieldOrder = []string{
	models.CostFieldPrice,
	models.CostFieldPayPrice,
	models.CostFieldOtherCost,
}

// GetCostEnabledFields 返回当前参与费用补全的字段列表（运行时视角，已加锁）。
// 空配置（未设置或清洗后为空）回退为默认只含 "price"，避免上线即被数百条
// 无效 0 元待办淹没（M7）。
func (c *Config) GetCostEnabledFields() []string {
	c.mu.RLock()
	s := c.CostEnabledFields
	c.mu.RUnlock()
	if s == "" {
		return []string{models.CostFieldPrice}
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		f := strings.TrimSpace(p)
		if knownCostFields[f] {
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		return []string{models.CostFieldPrice}
	}
	return out
}

// GetHuozhiSettings snapshots the 货殖 configuration under the read lock.
func (c *Config) GetHuozhiSettings() HuozhiSettings {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return HuozhiSettings{
		Enabled:          c.HuozhiEnabled,
		Domain:           c.HuozhiDomain,
		APIKey:           c.HuozhiAPIKey,
		BillPath:         c.HuozhiBillPath,
		TicketCategories: c.HuozhiTicketCategories,
	}
}

// normalizeHuozhiDomain trims whitespace and a trailing slash, and adds an
// https:// scheme when the user typed a bare host.
func normalizeHuozhiDomain(d string) string {
	d = strings.TrimSpace(d)
	d = strings.TrimRight(d, "/")
	if d == "" {
		return ""
	}
	if !strings.Contains(d, "://") {
		d = "https://" + d
	}
	return d
}

// normalizeBillPath keeps the bill-page path template sane: empty falls back to
// the default, and a template without the {id} placeholder gets it appended so
// the generated link always points at one specific bill.
func normalizeBillPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/bills/{id}"
	}
	if !strings.Contains(p, "{id}") {
		p = strings.TrimRight(p, "/") + "/{id}"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

// AuthTokenValue returns the current bearer token under the read lock.
func (c *Config) AuthTokenValue() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.AuthToken
}

// GetBackupIntervalHours returns the auto-backup interval (0 = disabled).
func (c *Config) GetBackupIntervalHours() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.BackupIntervalHours
}

// GetBackupFormat returns the backup payload kind (db/json/zip).
func (c *Config) GetBackupFormat() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.BackupFormat == "" {
		return "db"
	}
	return c.BackupFormat
}

// GetBackupRemote reports whether successful backups should be pushed to S3.
func (c *Config) GetBackupRemote() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.BackupRemote
}

// GetBackupKeep returns the snapshot retention count.
func (c *Config) GetBackupKeep() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.BackupKeep < 1 {
		return 10
	}
	return c.BackupKeep
}

// ReminderConfig is a point-in-time snapshot of the CalDAV task reminder
// (VTODO VALARM) trigger policy, safe to read under concurrent requests.
type ReminderConfig struct {
	Mode        string
	BeforeHours int
	DailyHour   int
	DailyMinute int
}

// GetReminderConfig snapshots the CalDAV reminder policy under the read lock.
func (c *Config) GetReminderConfig() ReminderConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return ReminderConfig{
		Mode:        c.ReminderMode,
		BeforeHours: c.ReminderBeforeHours,
		DailyHour:   c.ReminderDailyHour,
		DailyMinute: c.ReminderDailyMinute,
	}
}

func (c *Config) SaveToFile(path string) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	data := map[string]string{
		"theme":                    c.Theme,
		"storage_type":             c.StorageType,
		"image_format":             c.ImageFormat,
		"s3_endpoint":              c.S3Endpoint,
		"s3_bucket":                c.S3Bucket,
		"s3_region":                c.S3Region,
		"s3_access_key":            c.S3AccessKey,
		"s3_secret_key":            c.S3SecretKey,
		"s3_public_url":            c.S3PublicURL,
		"show_friends":             b2s(c.ShowFriends),
		"show_pay_price":           b2s(c.ShowPayPrice),
		"show_other_cost":          b2s(c.ShowOtherCost),
		"multi_currency":           b2s(c.MultiCurrency),
		"cost_enabled_fields":      c.CostEnabledFields,
		"reminder_mode":            c.ReminderMode,
		"reminder_before_hours":    strconv.Itoa(c.ReminderBeforeHours),
		"reminder_daily_hour":      strconv.Itoa(c.ReminderDailyHour),
		"reminder_daily_minute":    strconv.Itoa(c.ReminderDailyMinute),
		"ai_enabled":               b2s(c.AIEnabled),
		"ai_base_url":              c.AIBaseURL,
		"ai_model":                 c.AIModel,
		"ai_api_key":               c.AIAPIKey,
		"auth_token":               c.AuthToken,
		"huozhi_enabled":           b2s(c.HuozhiEnabled),
		"huozhi_domain":            c.HuozhiDomain,
		"huozhi_api_key":           c.HuozhiAPIKey,
		"huozhi_bill_path":         c.HuozhiBillPath,
		"huozhi_ticket_categories": c.HuozhiTicketCategories,
		"backup_interval_hours":    strconv.Itoa(c.BackupIntervalHours),
		"backup_keep":              strconv.Itoa(c.BackupKeep),
		"backup_format":            c.BackupFormat,
		"backup_remote":            b2s(c.BackupRemote),
	}

	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0600)
}

func (c *Config) LoadFromFile(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	var data map[string]string
	if err := json.Unmarshal(b, &data); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if v, ok := data["theme"]; ok {
		c.Theme = v
	}
	if v, ok := data["storage_type"]; ok {
		if c.AllowLocalStorage || v == "s3" {
			c.StorageType = v
		}
	}
	if v, ok := data["image_format"]; ok {
		c.ImageFormat = v
	}
	if v, ok := data["s3_endpoint"]; ok {
		c.S3Endpoint = v
	}
	if v, ok := data["s3_bucket"]; ok {
		c.S3Bucket = v
	}
	if v, ok := data["s3_region"]; ok {
		c.S3Region = v
	}
	if v, ok := data["s3_access_key"]; ok {
		c.S3AccessKey = v
	}
	if v, ok := data["s3_secret_key"]; ok {
		c.S3SecretKey = v
	}
	if v, ok := data["s3_public_url"]; ok {
		c.S3PublicURL = v
	}
	if v, ok := data["show_friends"]; ok {
		c.ShowFriends = v == "true"
	}
	if v, ok := data["show_pay_price"]; ok {
		c.ShowPayPrice = v == "true"
	}
	if v, ok := data["show_other_cost"]; ok {
		c.ShowOtherCost = v == "true"
	}
	if v, ok := data["multi_currency"]; ok {
		c.MultiCurrency = v == "true"
	}
	if v, ok := data["cost_enabled_fields"]; ok {
		c.CostEnabledFields = normalizeCostFields(v)
	}
	if v, ok := data["reminder_mode"]; ok {
		switch v {
		case "hours_before", "same_day":
			c.ReminderMode = v
		}
	}
	if v, ok := data["reminder_before_hours"]; ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 72 {
			c.ReminderBeforeHours = n
		}
	}
	if v, ok := data["reminder_daily_hour"]; ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 23 {
			c.ReminderDailyHour = n
		}
	}
	if v, ok := data["reminder_daily_minute"]; ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 59 {
			c.ReminderDailyMinute = n
		}
	}
	if v, ok := data["ai_enabled"]; ok {
		c.AIEnabled = v == "true"
	}
	if v, ok := data["ai_base_url"]; ok {
		c.AIBaseURL = v
	}
	if v, ok := data["ai_api_key"]; ok {
		c.AIAPIKey = v
	}
	if v, ok := data["ai_model"]; ok {
		c.AIModel = v
	}
	if v, ok := data["huozhi_enabled"]; ok {
		c.HuozhiEnabled = v == "true"
	}
	if v, ok := data["huozhi_domain"]; ok {
		c.HuozhiDomain = normalizeHuozhiDomain(v)
	}
	if v, ok := data["huozhi_api_key"]; ok {
		c.HuozhiAPIKey = v
	}
	if v, ok := data["huozhi_bill_path"]; ok {
		c.HuozhiBillPath = normalizeBillPath(v)
	}
	if v, ok := data["huozhi_ticket_categories"]; ok {
		c.HuozhiTicketCategories = strings.TrimSpace(v)
	}
	if v, ok := data["auth_token"]; ok {
		c.AuthToken = v
	}
	if v, ok := data["backup_interval_hours"]; ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			c.BackupIntervalHours = n
		}
	}
	if v, ok := data["backup_keep"]; ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			c.BackupKeep = n
		}
	}
	if v, ok := data["backup_format"]; ok {
		switch v {
		case "db", "json", "zip":
			c.BackupFormat = v
		}
	}
	if v, ok := data["backup_remote"]; ok {
		c.BackupRemote = v == "true"
	}

	return nil
}

// envLookup 读取环境变量：优先 MUJIAN_<KEY>，兼容无前缀旧名称 <KEY>。
func envLookup(key string) string {
	if v := os.Getenv("MUJIAN_" + key); v != "" {
		return v
	}
	return os.Getenv(key)
}

// getLegacyEnv 读取带历史专用前缀的配置项：优先 MUJIAN_<KEY>，再回退 legacy。
func getLegacyEnv(key, legacy string) string {
	if v := os.Getenv("MUJIAN_" + key); v != "" {
		return v
	}
	return os.Getenv(legacy)
}

func getEnv(key, def string) string {
	if v := envLookup(key); v != "" {
		return v
	}
	return def
}

func getEnvInt(key string, def int) int {
	if v := envLookup(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func b2s(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
