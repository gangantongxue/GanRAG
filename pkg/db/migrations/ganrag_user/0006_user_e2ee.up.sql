-- 0006_user_e2ee：OPAQUE 认证记录与 E2EE 密钥材料（每用户一行）
-- 口径见 docs/e2ee.md §5.2 / §12.3：服务器只存 OPAQUE RegistrationRecord、
-- key bundle / recovery bundle 密文与公开公钥，不保存密码、export_key、私钥明文。
-- 逻辑引用 users.id（同服务冗余 user_xid），禁止物理外键。
CREATE TABLE user_e2ee (
  id                 BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id            BIGINT UNSIGNED NOT NULL COMMENT '逻辑引用 users.id（同服务引用）',
  user_xid           VARCHAR(32)     NOT NULL COMMENT '冗余 users.xid（usr_<xid> 全串，同服务引用）',
  opaque_record      VARBINARY(512)  NOT NULL COMMENT 'RFC 9807 RegistrationRecord 序列化（客户端公钥 + masking key + Envelope）',
  opaque_suite       VARCHAR(64)     NOT NULL COMMENT 'OPAQUE 套件标识（注册与登录必须一致，未知套件拒绝）',
  key_bundle         VARBINARY(256)  NOT NULL COMMENT 'export_key 派生 KEK 加密的 key bundle 密文（服务器不可解密）',
  key_bundle_nonce   VARBINARY(12)   NOT NULL COMMENT 'key_bundle AES-256-GCM nonce',
  key_bundle_version SMALLINT UNSIGNED NOT NULL COMMENT 'key bundle 格式版本（KeyBundleV1=1）',
  recovery_bundle    VARBINARY(256)  NOT NULL COMMENT '恢复码派生 KEK 加密的同一 key bundle 密文（服务器不可解密）',
  recovery_nonce     VARBINARY(12)   NOT NULL COMMENT 'recovery_bundle AES-256-GCM nonce',
  recovery_salt      VARBINARY(16)   NOT NULL COMMENT '恢复码 KDF 盐（随密文上传，非机密）',
  recovery_version   SMALLINT UNSIGNED NOT NULL COMMENT '恢复码包装版本',
  ed25519_public_key VARBINARY(32)   NOT NULL COMMENT 'Ed25519 长期签名公钥（公开材料）',
  x25519_public_key  VARBINARY(32)   NOT NULL COMMENT 'X25519 长期协商公钥（公开材料）',
  created_at         DATETIME        NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at         DATETIME        NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  UNIQUE KEY uk_user_e2ee_user_id (user_id),
  UNIQUE KEY uk_user_e2ee_user_xid (user_xid)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
