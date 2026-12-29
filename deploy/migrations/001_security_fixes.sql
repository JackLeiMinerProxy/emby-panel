-- ============================================================================
-- 001_security_fixes.sql —— 安全审查修复升级脚本（存量 PostgreSQL 部署用）
--
-- 对应安全审查报告的数据库层变更：
--   * users.disabled_reason：区分到期自动禁用(expired)与手动封禁(manual)，
--     到期禁用后续费/兑换自动恢复（M2）；
--   * 用户名大小写不敏感唯一索引（M17：防大小写变体重复注册/导入撞名）；
--   * 求片唯一约束扩展 media_type（电影与剧集可共享同一 TMDB ID）；
--   * 枚举值 CHECK 约束（L17：防脏数据绕过应用层校验）；
--   * setup_done 初始化标记（零配置 /setup 引导）。
--
-- 幂等：可重复执行。注意：
--   * 存量重名用户名（大小写不敏感）会导致唯一索引创建失败：请先去重；
--   * 存量违反枚举约束的行会导致 CHECK 添加失败：请先清洗；
--   * 零配置内嵌模式启动时已自动执行这些变更（schema.sql 内嵌于二进制），
--     无需手动运行本脚本；本脚本面向显式 PGHOST 外部库调试/存量部署。
--
-- 用法：psql -d embypanel -f deploy/migrations/001_security_fixes.sql
-- ============================================================================

BEGIN;

-- 禁用原因列（到期自动恢复依赖）
ALTER TABLE users ADD COLUMN IF NOT EXISTS disabled_reason TEXT NOT NULL DEFAULT '';

-- 用户名大小写不敏感唯一
DROP INDEX IF EXISTS idx_users_username;
CREATE UNIQUE INDEX IF NOT EXISTS uq_users_username_lower ON users (lower(username));

-- 求片唯一约束：用户 + TMDB ID + 媒体类型
DROP INDEX IF EXISTS uq_media_requests_user_tmdb;
CREATE UNIQUE INDEX IF NOT EXISTS uq_media_requests_user_tmdb_type ON media_requests (user_id, tmdb_id, media_type);

-- 枚举值 CHECK 约束（幂等重建）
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

-- 初始化标记（已有管理员的存量库由启动时 AdminCount>0 判定为已初始化）
INSERT INTO system_config (key, value) VALUES ('setup_done', '0')
ON CONFLICT (key) DO NOTHING;

COMMIT;
