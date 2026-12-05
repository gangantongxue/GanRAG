-- 0006_user_e2ee down：删除 E2EE 密钥材料表（回滚前请确认无恢复码依赖）
DROP TABLE IF EXISTS user_e2ee;
