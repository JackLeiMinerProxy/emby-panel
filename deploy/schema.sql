-- ============================================================================
-- Emby 用户自助管理面板 —— PostgreSQL 完整建表 & 初始化脚本
-- 适用：PostgreSQL 13+（Ubuntu 22.04/24.04 自带版本均可）
-- 用法：
--   零配置模式：服务首次启动自动执行内嵌于二进制的本脚本（幂等），无需手动建库；
--   外部 PostgreSQL（调试覆盖）：psql -d embypanel -f deploy/schema.sql
--   存量库升级也可单独执行 deploy/migrations/001_security_fixes.sql。
-- 安全说明：
--   * 主密钥（PANEL_MASTER_KEY）绝不入库，本脚本不包含任何密钥字段；
--   * local_password_hash 为 bcrypt 单向哈希，是登录唯一凭证；
--   * encrypted_password 为 AES-256-GCM 密文，仅用于迁移导出，不参与登录；
--   * 仅"纯 bcrypt 哈希导入"分支允许 encrypted_password 为空串，其余写入路径
--     由应用层强制双存。
-- ============================================================================

BEGIN;

-- ----------------------------------------------------------------------------
-- 1. 系统配置表（键值对；不含任何密钥明文以外的敏感凭证由环境变量优先）
-- ----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS system_config (
    key         TEXT PRIMARY KEY,
    value       TEXT NOT NULL DEFAULT '',
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ----------------------------------------------------------------------------
-- 2. 本地管理员表（面板后台账号，与 Emby 管理员身份相互独立）
-- ----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS admins (
    id            BIGSERIAL PRIMARY KEY,
    username      TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,               -- bcrypt
    display_name  TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ----------------------------------------------------------------------------
-- 3. 用户绑定表（面板核心表）
--    同步策略：Emby 同步只更新 emby_user_id/username/avatar_url/is_admin_emby
--    基础信息；到期时间、白名单、配额、密码等本地字段绝不覆盖。
-- ----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS users (
    id                    BIGSERIAL PRIMARY KEY,
    emby_user_id          TEXT NOT NULL UNIQUE,          -- 绑定的 Emby UserId
    username              TEXT NOT NULL,
    avatar_url            TEXT NOT NULL DEFAULT '',      -- Emby 头像相对路径（面板代理输出）
    is_admin_emby         BOOLEAN NOT NULL DEFAULT FALSE,-- Emby 侧管理员标记（仅展示）
    is_whitelist          BOOLEAN NOT NULL DEFAULT FALSE,-- 白名单：永不过期、免时效拦截；不豁免求片额度
    max_stream            INTEGER NOT NULL DEFAULT 0 CHECK (max_stream >= 0), -- 0=不限
    monthly_request_quota INTEGER CHECK (monthly_request_quota IS NULL OR monthly_request_quota >= 0), -- NULL=跟随全局
    monthly_request_used  INTEGER NOT NULL DEFAULT 0 CHECK (monthly_request_used >= 0), -- 当月已用
    gift_balance          INTEGER NOT NULL DEFAULT 0 CHECK (gift_balance >= 0),         -- 一次性赠送余额
    is_first_gifted       BOOLEAN NOT NULL DEFAULT FALSE,-- 首次赠送只发一次
    expire_at             TIMESTAMPTZ,                   -- 到期时间；白名单忽略
    local_password_hash   TEXT NOT NULL DEFAULT '',      -- bcrypt，登录唯一凭证
    encrypted_password    TEXT NOT NULL DEFAULT '',      -- AES-GCM 密文，仅迁移导出
    status                TEXT NOT NULL DEFAULT 'active'
                          CHECK (status IN ('active','disabled','archived')),
    ban_note              TEXT NOT NULL DEFAULT '',      -- 封禁备注
    disabled_reason       TEXT NOT NULL DEFAULT '',      -- 禁用原因：''/expired(到期自动)/manual(手动封禁)
    note                  TEXT NOT NULL DEFAULT '',
    first_gifted_at       TIMESTAMPTZ,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_users_expire_at   ON users (expire_at);
CREATE INDEX IF NOT EXISTS idx_users_whitelist   ON users (is_whitelist);
CREATE INDEX IF NOT EXISTS idx_users_status      ON users (status);
-- M17：用户名大小写不敏感唯一索引（替换旧普通索引；存量重名用户名需先去重）
DROP INDEX IF EXISTS idx_users_username;
CREATE UNIQUE INDEX IF NOT EXISTS uq_users_username_lower ON users (lower(username));
-- 升级兼容：存量库补充 disabled_reason 列（幂等；区分到期自动禁用与手动封禁）
ALTER TABLE users ADD COLUMN IF NOT EXISTS disabled_reason TEXT NOT NULL DEFAULT '';

-- ----------------------------------------------------------------------------
-- 4. 续费/兑换台账（只增不改，记录每次时效与关键配置变更）
-- ----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS renewals (
    id            BIGSERIAL PRIMARY KEY,
    user_id       BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    operator      TEXT NOT NULL DEFAULT '',   -- 操作人：管理员用户名 / 用户名自助 / system
    kind          TEXT NOT NULL DEFAULT 'renew', -- renew/redeem/whitelist_redeem/admin_adjust/import/gift/whitelist
    package_days  INTEGER NOT NULL DEFAULT 0,
    old_expire_at TIMESTAMPTZ,
    new_expire_at TIMESTAMPTZ,
    code          TEXT NOT NULL DEFAULT '',   -- 关联卡密（如有）
    note          TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_renewals_user_id    ON renewals (user_id);
CREATE INDEX IF NOT EXISTS idx_renewals_created_at ON renewals (created_at);

-- ----------------------------------------------------------------------------
-- 5. 兑换卡密表（valid_days 保存实际绑定天数：预设或自定义，兑换以它为准）
-- ----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS redeem_codes (
    id              BIGSERIAL PRIMARY KEY,
    code            TEXT NOT NULL UNIQUE,
    valid_days      INTEGER NOT NULL CHECK (valid_days > 0),  -- 自定义天数必须为正整数
    status          TEXT NOT NULL DEFAULT 'unused'
                    CHECK (status IN ('unused','used','void')),
    created_by      TEXT NOT NULL DEFAULT '',
    used_by_user_id BIGINT REFERENCES users(id) ON DELETE SET NULL,
    used_at         TIMESTAMPTZ,
    voided_at       TIMESTAMPTZ,
    void_reason     TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_redeem_codes_status ON redeem_codes (status);
-- code 唯一索引由 UNIQUE 约束自动创建

-- ----------------------------------------------------------------------------
-- 6. 求片表（不提供分辨率字段；影片由 TMDB 条目确定）
-- ----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS media_requests (
    id             BIGSERIAL PRIMARY KEY,
    user_id        BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    tmdb_id        INTEGER NOT NULL,
    title          TEXT NOT NULL,
    media_type     TEXT NOT NULL CHECK (media_type IN ('movie','tv')),
    year           INTEGER NOT NULL DEFAULT 0,
    poster_path    TEXT NOT NULL DEFAULT '',
    overview       TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT 'requested'
                   CHECK (status IN ('requested','downloading','completed','rejected')),
    admin_note     TEXT NOT NULL DEFAULT '',
    consumes_quota BOOLEAN NOT NULL DEFAULT TRUE,  -- 是否占用额度
    gift_consumed  BOOLEAN NOT NULL DEFAULT FALSE, -- 本次是否消耗赠送余额（撤销按原路返还）
    quota_returned BOOLEAN NOT NULL DEFAULT FALSE, -- 防重复返还
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- 同用户 + tmdb_id + media_type 唯一：数据库层面兜底防重复求片
-- （电影与剧集可能共享同一 TMDB ID，类型必须参与唯一约束）
DROP INDEX IF EXISTS uq_media_requests_user_tmdb;
CREATE UNIQUE INDEX IF NOT EXISTS uq_media_requests_user_tmdb_type ON media_requests (user_id, tmdb_id, media_type);
CREATE INDEX IF NOT EXISTS idx_media_requests_status     ON media_requests (status);
CREATE INDEX IF NOT EXISTS idx_media_requests_tmdb_id    ON media_requests (tmdb_id);
CREATE INDEX IF NOT EXISTS idx_media_requests_created_at ON media_requests (created_at);

-- ----------------------------------------------------------------------------
-- 7. 全局审计日志（只增不删：不提供任何 DELETE 接口/语句）
-- ----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS audit_logs (
    id          BIGSERIAL PRIMARY KEY,
    actor_type  TEXT NOT NULL DEFAULT 'system',  -- admin/user/system/anonymous
    actor_id    BIGINT NOT NULL DEFAULT 0,
    actor_name  TEXT NOT NULL DEFAULT '',
    action      TEXT NOT NULL,
    target_type TEXT NOT NULL DEFAULT '',
    target_id   TEXT NOT NULL DEFAULT '',
    detail      TEXT NOT NULL DEFAULT '',
    ip          TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_audit_logs_created_at ON audit_logs (created_at);
CREATE INDEX IF NOT EXISTS idx_audit_logs_action     ON audit_logs (action);
CREATE INDEX IF NOT EXISTS idx_audit_logs_actor      ON audit_logs (actor_type, actor_id);

-- ----------------------------------------------------------------------------
-- 8. 公告主表（站外/站内两条独立记录；内容变更自动递增 version）
-- ----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS announcements (
    id         BIGSERIAL PRIMARY KEY,
    kind       TEXT NOT NULL UNIQUE CHECK (kind IN ('external','internal')),
    content    TEXT NOT NULL DEFAULT '',
    enabled    BOOLEAN NOT NULL DEFAULT FALSE,
    must_read  BOOLEAN NOT NULL DEFAULT FALSE,  -- 强制滚动读完才能关闭
    version    INTEGER NOT NULL DEFAULT 1,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ----------------------------------------------------------------------------
-- 9. 公告阅读记录（user_id+kind+version 唯一；版本更新后自动重新弹窗）
-- ----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS announcement_reads (
    id      BIGSERIAL PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind    TEXT NOT NULL CHECK (kind IN ('external','internal')),
    version INTEGER NOT NULL,
    read_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (user_id, kind, version)
);
CREATE INDEX IF NOT EXISTS idx_announcement_reads_user ON announcement_reads (user_id);

-- ----------------------------------------------------------------------------
-- 10. 同步差异表（每次同步运行生成一批；处理后标记 handled）
-- ----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS sync_diffs (
    id             BIGSERIAL PRIMARY KEY,
    run_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    kind           TEXT NOT NULL CHECK (kind IN ('added','removed','changed')),
    emby_user_id   TEXT NOT NULL,
    emby_name      TEXT NOT NULL DEFAULT '',
    emby_avatar    TEXT NOT NULL DEFAULT '',
    is_admin_emby  BOOLEAN NOT NULL DEFAULT FALSE,
    local_user_id  BIGINT REFERENCES users(id) ON DELETE SET NULL,
    local_name     TEXT NOT NULL DEFAULT '',
    changes        TEXT NOT NULL DEFAULT '',
    handled        BOOLEAN NOT NULL DEFAULT FALSE,
    handled_action TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_sync_diffs_run_at  ON sync_diffs (run_at);
CREATE INDEX IF NOT EXISTS idx_sync_diffs_handled ON sync_diffs (handled);

-- ----------------------------------------------------------------------------
-- 11. 导入批次与逐行结果（导入报告留痕）
-- ----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS import_batches (
    id              BIGSERIAL PRIMARY KEY,
    filename        TEXT NOT NULL DEFAULT '',
    operator        TEXT NOT NULL DEFAULT '',
    total_rows      INTEGER NOT NULL DEFAULT 0,
    success_rows    INTEGER NOT NULL DEFAULT 0,
    failed_rows     INTEGER NOT NULL DEFAULT 0,
    skipped_rows    INTEGER NOT NULL DEFAULT 0,
    fail_mode       TEXT NOT NULL DEFAULT 'skip',   -- skip=跳过失败行 / rollback=部分失败整体回滚
    sync_emby       BOOLEAN NOT NULL DEFAULT FALSE,
    conflict_policy TEXT NOT NULL DEFAULT 'skip',   -- skip/overwrite_policy/reset_password
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS import_results (
    id           BIGSERIAL PRIMARY KEY,
    batch_id     BIGINT NOT NULL REFERENCES import_batches(id) ON DELETE CASCADE,
    line_no      INTEGER NOT NULL,
    emby_user_id TEXT NOT NULL DEFAULT '',
    username     TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL,                     -- success/failed/skipped
    reason       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_import_results_batch ON import_results (batch_id);

-- ----------------------------------------------------------------------------
-- 12. 枚举值 CHECK 约束（L17：防脏数据绕过应用层校验；幂等重建）
--     存量行若违反约束会导致升级失败：请先清洗数据再执行。
-- ----------------------------------------------------------------------------
ALTER TABLE renewals DROP CONSTRAINT IF EXISTS chk_renewals_kind;
ALTER TABLE renewals ADD CONSTRAINT chk_renewals_kind
    CHECK (kind IN ('renew','redeem','whitelist_redeem','admin_adjust','import','gift','whitelist'));
ALTER TABLE import_batches DROP CONSTRAINT IF EXISTS chk_import_batches_fail_mode;
ALTER TABLE import_batches ADD CONSTRAINT chk_import_batches_fail_mode
    CHECK (fail_mode IN ('skip','rollback'));
ALTER TABLE import_batches DROP CONSTRAINT IF EXISTS chk_import_batches_conflict_policy;
ALTER TABLE import_batches ADD CONSTRAINT chk_import_batches_conflict_policy
    CHECK (conflict_policy IN ('skip','overwrite_policy','reset_password'));
ALTER TABLE import_results DROP CONSTRAINT IF EXISTS chk_import_results_status;
ALTER TABLE import_results ADD CONSTRAINT chk_import_results_status
    CHECK (status IN ('success','failed','skipped'));
ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_users_disabled_reason;
ALTER TABLE users ADD CONSTRAINT chk_users_disabled_reason
    CHECK (disabled_reason IN ('','expired','manual'));

-- ----------------------------------------------------------------------------
-- 种子数据：系统配置默认值（幂等）
--   * 密钥类配置默认空串：运行时优先读取环境变量，后台页面可填写；
--   * 主密钥永远不在这里出现。
-- ----------------------------------------------------------------------------
INSERT INTO system_config (key, value) VALUES
    ('emby_url', ''),
    ('emby_api_key', ''),
    ('emby_template_user_id', ''),
    ('tmdb_api_key', ''),
    ('webhook_url', ''),
    ('monthly_default_quota', '3'),          -- 全局默认月度求片额度
    ('first_gift_quota', '2'),               -- 新用户一次性首次赠送求片次数
    ('expiry_threshold_days', '7'),          -- 求片时效拦截阈值（天），0=关闭
    ('expire_check_interval_minutes', '60'), -- 到期检测周期（分钟）
    ('rate_limit_per_minute', '30'),         -- 通用接口限流（次/分钟/主体）
    ('session_ttl_hours', '168'),            -- 会话有效期（小时）
    ('csv_field_map', ''),                   -- CSV 字段映射 JSON（空=默认表头）
    ('last_monthly_reset', ''),              -- 每月重置标记 YYYY-MM（防重复重置）
    ('setup_done', '0')                      -- 初始化标记：/setup 创建首位管理员后置 1
ON CONFLICT (key) DO NOTHING;

-- 种子数据：两条独立公告（默认关闭）
INSERT INTO announcements (kind, content, enabled, must_read, version) VALUES
    ('external', '欢迎使用 Emby 自助管理面板。请遵守站点规则，合理使用求片额度。', FALSE, FALSE, 1),
    ('internal', '站内公告：如有问题请联系管理员。', FALSE, FALSE, 1)
ON CONFLICT (kind) DO NOTHING;

COMMIT;