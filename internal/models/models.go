// Package models 定义面板核心数据模型与业务常量。
package models

import "time"

// ---- 角色 / 状态常量 ----

const (
	RoleAdmin = "admin" // 面板管理员（本地管理员表）
	RoleUser  = "user"  // 普通用户（用户绑定表）

	UserActive   = "active"   // 正常
	UserDisabled = "disabled" // 禁用（到期自动禁用或管理员封禁）
	UserArchived = "archived" // 归档（Emby 侧已删除等）

	CardUnused = "unused" // 未使用
	CardUsed   = "used"   // 已使用
	CardVoid   = "void"   // 已作废

	ReqRequested   = "requested"   // 已求片（黄）
	ReqDownloading = "downloading" // 下载中（蓝）
	ReqCompleted   = "completed"   // 已入库（绿）
	ReqRejected    = "rejected"    // 已拒绝（红）

	MediaMovie = "movie" // 电影
	MediaTV    = "tv"    // 剧集

	AnnounceExternal = "external" // 站外公告（先弹）
	AnnounceInternal = "internal" // 站内公告（后弹）

	DiffAdded   = "added"   // Emby 新增用户
	DiffRemoved = "removed" // Emby 已删除用户
	DiffChanged = "changed" // 信息不一致

	SyncMerge   = "merge"   // 合并入库
	SyncIgnore  = "ignore"  // 忽略
	SyncArchive = "archive" // 归档
)

// PresetPackages 预设续费套餐（天）。卡密另支持自定义正整数天数。
var PresetPackages = []int{30, 90, 180, 365}

// Admin 本地管理员。
type Admin struct {
	ID           int64
	Username     string
	PasswordHash string
	DisplayName  string
	CreatedAt    time.Time
}

// User 用户绑定表。本地业务字段（到期/白名单/配额/密码等）以面板为准，
// Emby 同步只更新 EmbyUserID/Username/AvatarURL/IsAdminEmby 基础信息。
type User struct {
	ID                  int64
	EmbyUserID          string
	Username            string
	AvatarURL           string // Emby 头像相对地址（经面板代理输出，不暴露 Emby 地址）
	IsAdminEmby         bool   // 该用户在 Emby 侧是否管理员（仅展示）
	IsWhitelist         bool   // 白名单：永不过期、不受时效拦截；不豁免求片额度
	MaxStream           int    // 最大同时播放流（0=不限），同步到 Emby Policy
	MonthlyRequestQuota *int   // 自定义月度求片额度；nil=跟随全局默认
	MonthlyRequestUsed  int    // 当月已用求片数（每月 1 号清零）
	GiftBalance         int    // 一次性首次赠送剩余次数（不随月度重置重复发放）
	IsFirstGifted       bool   // 是否已发放过首次赠送（保证只发一次）
	ExpireAt            *time.Time
	LocalPasswordHash   string // bcrypt，登录唯一凭证
	EncryptedPassword   string // AES-GCM 密文，仅迁移导出；纯哈希导入分支可为空
	Status              string
	BanNote             string // 封禁备注
	DisabledReason      string // 禁用原因：''=未禁用 / expired=到期自动禁用 / manual=管理员封禁
	Note                string
	FirstGiftedAt       *time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time

	// ---- 计算字段（不入库） ----
	RemainingDays  int // 剩余天数；白名单固定 -1 表示永不过期；无到期时间按 0
	EffectiveQuota int // 生效月度额度（自定义>0 优先，否则全局默认）
}

// RemainingQuota 当月剩余可用求片次数 = 生效额度 + 赠送余额 - 已用。
func (u *User) RemainingQuota() int {
	return u.EffectiveQuota + u.GiftBalance - u.MonthlyRequestUsed
}

// SanitizedView 返回供前端渲染的脱敏副本：清空密码哈希与密文，
// 普通用户页面一律使用本副本，杜绝敏感凭证进入模板数据（L9）。
func (u *User) SanitizedView() User {
	v := *u
	v.LocalPasswordHash = ""
	v.EncryptedPassword = ""
	return v
}

// Renewal 续费/兑换台账。
type Renewal struct {
	ID          int64
	UserID      int64
	Username    string // 联表展示
	Operator    string // 操作人（管理员用户名 / 用户名自助 / system）
	Kind        string // renew/redeem/whitelist_redeem/admin_adjust/import/gift
	PackageDays int
	OldExpireAt *time.Time
	NewExpireAt *time.Time
	Code        string // 兑换卡密（如有）
	Note        string
	CreatedAt   time.Time
}

// Card 兑换卡密。ValidDays 保存实际绑定天数（预设或自定义），兑换以它为准。
type Card struct {
	ID             int64
	Code           string
	ValidDays      int
	Status         string
	CreatedBy      string
	UsedByUserID   *int64
	UsedByUsername string // 联表展示
	UsedAt         *time.Time
	VoidedAt       *time.Time
	VoidReason     string
	CreatedAt      time.Time
}

// MediaRequest 求片记录。不提供分辨率字段（由 TMDB 条目决定影片）。
type MediaRequest struct {
	ID            int64
	UserID        int64
	Username      string // 联表展示
	TmdbID        int
	Title         string
	MediaType     string // movie/tv
	Year          int
	PosterPath    string
	Overview      string
	Status        string
	AdminNote     string
	ConsumesQuota bool // 是否占用额度
	GiftConsumed  bool // 该次提交是否消耗赠送余额（撤销时按原路返还）
	QuotaReturned bool // 是否已返还（防重复返还）
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Announcement 公告主表。修改内容自动递增 Version，阅读记录按版本失效。
type Announcement struct {
	ID        int64
	Kind      string // external/internal
	Content   string
	Enabled   bool
	MustRead  bool
	Version   int
	UpdatedAt time.Time
}

// AnnouncementRead 公告阅读记录（user_id+kind+version 唯一）。
type AnnouncementRead struct {
	ID      int64
	UserID  int64
	Kind    string
	Version int
	ReadAt  time.Time
}

// AuditLog 全局审计日志，只增不删。
type AuditLog struct {
	ID         int64
	ActorType  string // admin/user/system/anonymous
	ActorID    int64
	ActorName  string
	Action     string
	TargetType string
	TargetID   string
	Detail     string
	IP         string
	CreatedAt  time.Time
}

// SyncDiff 同步差异条目（每次同步运行生成一批）。
type SyncDiff struct {
	ID            int64
	RunAt         time.Time
	Kind          string // added/removed/changed
	EmbyUserID    string
	EmbyName      string
	EmbyAvatar    string
	IsAdminEmby   bool
	LocalUserID   *int64
	LocalName     string
	Changes       string // 不一致说明
	Handled       bool
	HandledAction string
}

// ImportRow CSV 导入解析后的一行（含校验结果）。
type ImportRow struct {
	Line          int // 文件行号（含表头偏移）
	EmbyUserID    string
	Username      string
	ExpireAt      string
	IsWhitelist   string
	MaxStream     string
	Quota         string
	Used          string
	Note          string
	Status        string
	BcryptHash    string
	PlainPassword string // 仅导入瞬时驻留内存，入库后立即从内存清除
	Errors        []string
	Action        string // new/update（预览阶段判定）
}

// ImportResult 单行导入结果。
type ImportResult struct {
	Line       int
	EmbyUserID string
	Username   string
	Status     string // success/failed/skipped
	Reason     string
}
