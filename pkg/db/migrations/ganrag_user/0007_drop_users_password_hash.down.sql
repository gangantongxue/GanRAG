-- 0007_drop_users_password_hash down：结构回滚（加回列，默认空串）
-- 注意：bcrypt 哈希不可从 user_e2ee 还原，回滚后老账号需重新走 bcrypt 注册流程。
ALTER TABLE users ADD COLUMN password_hash VARCHAR(100) NOT NULL DEFAULT '' COMMENT 'bcrypt 结果（已废弃，仅结构回滚）' AFTER username;
