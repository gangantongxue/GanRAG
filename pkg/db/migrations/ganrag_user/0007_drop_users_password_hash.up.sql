-- 0007_drop_users_password_hash：认证切换 OPAQUE 后服务器不再保存密码哈希
-- 迁移时 ganrag_user.users 为空（一次性切换口径，见 docs/e2ee.md §12.3），无需数据迁移。
ALTER TABLE users DROP COLUMN password_hash;
