# User 服务架构选型

## 概述

账号生命周期管理服务，对内暴露 gRPC 接口，数据持久化到 MySQL。

负责：注册（邮箱验证码 + OPAQUE 两轮）、登录（OPAQUE 两轮，双 token 签发）、token 轮换、用户信息查询、修改密码、找回密码（「忘记密码接口」）、登录设备管理（「登录设备管理接口」）、邮箱验证码发送与校验（Redis，「Redis 与邮箱验证码」）。
不负责：access token 校验（由 Gateway 负责）、限流（由 Gateway 负责）、面向前端的 HTTP 接口（由 Gateway 转发）。

## 技术选型

### 数据库

**选型：MySQL + GORM + golang-migrate**（与项目总体架构文档一致）

- MySQL：主数据存储，账号属持久核心数据
- GORM：模型定义、连接池管理、迁移钩子
- golang-migrate：SQL up/down 成对迁移，版本可回滚
- 详细选型理由见 [docs/architecture.md](../../../docs/architecture.md)

### 认证与密码存储

**选型：OPAQUE（RFC 9807，[github.com/bytemare/opaque](https://github.com/bytemare/opaque) v0.18.0）** —— 2026-12-05 已落地

- 服务器全程不接收明文密码、不保存密码哈希（`users.password_hash` 已由迁移 `0007` 删除）
- 套件与 [docs/e2ee.md](../../../docs/e2ee.md) §11.1 一致：Ristretto255-SHA512 + HKDF/HMAC/SHA-512 + Argon2id（库 `DefaultConfiguration`）
- 服务端密钥材料（私钥 + 公钥 + OPRF 全局种子 + 身份）单值 base64 存配置 `opaque.key_material`（`GANRAG_OPAQUE_KEY_MATERIAL`），用 `go run ./cmd/keygen` 生成；缺失或身份不一致时拒绝启动
- 威胁模型 A 下的弱密码离线猜测为已知残余风险（见 e2ee.md §2.4），需前端强密码策略配合

### Token 方案

**选型：双 token（access JWT + refresh 不透明令牌）**

- access token：JWT（golang-jwt/jwt/v5，HS256），短期有效，Gateway 用共享密钥本地校验，**不回源 user 服务**
- refresh token：随机不透明串，SHA-256 哈希后存 MySQL `sessions` 表（每设备一行），支持轮换与吊销

选型原因见下文「认证设计」。

### 通信协议

**选型：gRPC**

- 与其余内部服务一致，Protobuf 强类型接口

## 职责

- 用户注册（邮箱验证码校验，email 唯一）
- 用户登录（OPAQUE KE1/KE2/KE3，校验通过后签发双 token，按设备建立会话）
- refresh token 轮换（每次刷新原地更新会话 token_hash）
- 用户信息查询（供 Gateway / 其他服务按 ID 查询）
- 修改密码（OPAQUE 三轮：旧密码 KE 握手 + 新密码重新注册 + 提交新 key bundle，成功后吊销全部会话）
- 找回密码（邮箱验证码重置，成功后吊销该用户全部会话）——「忘记密码接口」
- 登录设备管理（设备列表 / 踢设备下线）——「登录设备管理接口」
- E2EE 密钥材料托管（OPAQUE RegistrationRecord + key bundle / recovery bundle 密文 + 公钥）——2026-12-05 已落地；恢复码重置与客户端密钥栈未实现（见 [docs/e2ee.md](../../../docs/e2ee.md)）

**明确不做**（YAGNI，需求出现再加）：

- 第三方登录（OAuth）
- 用户列表、禁用 / 删除等管理接口
- 会话黑名单（access token 短期有效，自然过期即可）
- 邮箱查重以外的搜索能力

## 认证设计（双 token）

### 设计决策

| 决策点 | 结论 | 原因 |
|--------|------|------|
| 签发方 | user 服务签发，Gateway 校验 | 账号凭证的签发与校验分离：密钥由 user（签发）与 Gateway（校验）通过共享配置持有，user 不感知请求链路 |
| access token | JWT HS256，有效期 **15 分钟** | Gateway 本地验签零回源；短期限制泄露窗口 |
| refresh token | 32 字节随机数（base64url），有效期 **7 天**，`sessions.token_hash` 只存 SHA-256 哈希 | 不可伪造、可吊销；哈希存储即使库泄密也无法直接使用 |
| 刷新策略 | **轮换（rotation）**：Refresh 时签发新 access + 新 refresh，`sessions.token_hash` **原地更新**为新哈希（`last_active_at` 顺带更新） | 会话按设备一行，轮换不增行；**不做重用检测**，旧 token 复用按无效拒绝（最简语义，已裁决） |
| 改密行为 | 修改密码 / 找回密码成功后删除该用户全部 `sessions` 行 | 已登录会话在 access 过期（≤15 分钟）后需重新登录 |
| 验证码存储 | 注册 / 找回密码的邮箱验证码存 **Redis**（TTL 5 分钟、一次性、失败 5 次作废、发送 60s 限频） | 过期与一次性语义由 Redis 天然承担，不建表；key 规范 `user:email_code:<scene>:<email>`（见根 AGENTS.md「Redis Key 规范」） |

### Token 流转

```
注册/登录 ──user──▶ { access(15m), refresh(7d) }
   │
   ▼ 前端携带 access
Gateway ──本地验签（共享密钥）──▶ 通过则转发，用户 xid 注入请求上下文
   │
   ▼ access 过期（401）
前端调 /auth/refresh ──Gateway 转发（无需 access）──▶ user.Refresh(refresh)
   │                                              └─ 轮换：旧 refresh 作废，返回新对
   ▼
旧 refresh 复用（轮换后）──▶ 按无效拒绝，返回 Unauthenticated
```

- refresh 请求**必须绕过 access 校验**：Gateway 的 `/auth/refresh` 路由不做认证，直接转发
- access token 中携带 `sub`（用户 xid 全串）与 `username`（展示名）；Gateway 解析后将用户 xid 透传给下游服务
- 用户禁用（`status=0`）后，refresh 与新登录均拒绝；access 在其自然过期前仍可通过验签（15 分钟窗口可接受）

## 端到端加密认证（2026-12-05 注册/登录/改密已落地）

> 设计见 [docs/e2ee.md](../../../docs/e2ee.md)；本节列对 User 服务的影响与落地细节。
> **已落地**：注册两轮、登录两轮、改密三轮、`user_e2ee` 迁移、移除 bcrypt、Gateway 多轮 auth 路由、Redis 认证短态与登录失败退避。
> **未实现**：忘记密码 / 恢复码重置（依赖客户端密钥栈）、E2EE 私聊消息层。

### 目标流程

| 流程 | 目标态 |
|------|--------|
| 注册 | 邮箱验证码 → OPAQUE 注册两轮（`RegistrationRequest` / `RegistrationResponse` / `Finalize`）→ 上传 `RegistrationRecord` + `export_key` 加密的 key bundle + 恢复码加密的 recovery bundle + 公钥 → 写 `user_e2ee` |
| 登录 | OPAQUE `KE1` → 服务端 `KE2`（未知用户返回伪记录防枚举）→ 客户端 `KE3` → 服务端 `ServerFinish` → 签发现有 access/refresh token，返回 key bundle 密文 |
| 改密 | 旧密码 KE 握手 → 新密码重新 OPAQUE 注册 → 客户端用新 `export_key` 重加密同一 key bundle → 提交后原子替换 `user_e2ee`（recovery 保持不变）→ 吊销全部 sessions |
| 重置 | 邮箱验证码 + 恢复码解密 recovery bundle → Ed25519 挑战签名证明持有旧 key bundle → 新密码重新注册 → 替换 `user_e2ee` → 吊销全部 sessions；无恢复码则明确警告历史私聊不可解密 |

### 影响

- **表**：`user_e2ee` 已随迁移 `0006` 落地（见 [docs/database.md](../../../docs/database.md)）；`users.password_hash` 已由 `0007` 一次性删除；`sessions` / 双 token 模型不变。
- **接口**：注册 `RegisterStart/RegisterFinish`、登录 `LoginStart/LoginFinish`、改密 `ChangePasswordStart/Finish/Commit`；Gateway 路由 `/api/v1/auth/register/*`、`/api/v1/auth/login/*`、`/api/v1/users/me/password/{start,finish,commit}`。
- **Redis**（一次性、带 TTL）：注册待定态 `user:opaque_register:<id>`（10 分钟）、登录短态 `user:opaque_login:<id>`（2 分钟）、改密票据 `user:opaque_change:<id>`（5 分钟）、登录失败计数 `user:opaque_fail:<sha256(email)>`（15 分钟窗口、10 次退避）；恢复码挑战 `user:e2ee_recovery:<user_xid>` 待重置流程落地时新增。
- **服务端秘密**：`oprf_seed` 与 OPAQUE `server_private_key` 打包在配置 `opaque.key_material`，不入库；轮换会导致所有用户 Envelope 失效（需重新注册）。
- **限流/防枚举**：登录 start/finish 走 auth 限流桶；不存在邮箱按伪记录返回结构合法 KE2（临时 xid 作为 client identity）；KE3 失败统一 `Unauthenticated`；同邮箱失败尝试计数退避。
- **改密约束**：必须提交与库中一致的 Ed25519/X25519 长期身份公钥（防止不持有恢复码即可换身份）；`recovery_*` 字段沿用旧值。
- **职责变化**：由「校验密码哈希」改为「运行 OPAQUE 协议 + 托管密文密钥材料」；不新增独立认证服务。
- **威胁模型 A**：服务器可能被入侵/好奇，但不主动修改客户端代码；服务端重置账号密码不能解密旧 key bundle（新 `export_key` ≠ 旧），但弱密码可被离线字典攻击（OPAQUE 固有限制），需强密码策略 + Argon2id。详见 [docs/e2ee.md](../../../docs/e2ee.md) §2.4。

### 明确不做

- 不用挑战签名替代 OPAQUE AKE（恢复码重置中的 Ed25519 持有证明除外，它不参与登录认证）；
- 不自研 OPRF、盲化、KDF 组合或 ciphersuite；
- 不在 User 服务保存明文密码、`export_key`、私钥、恢复码；
- 不把 AI 聊天/RAG 纳入 E2EE（服务端必须读取明文）；
- 不承诺防御服务端下发恶意前端（威胁模型 A 明确不防这一层；需要可信客户端另行设计）。

## 接口设计

Proto 文件位置：`api/proto/user/v1/user.proto`（生成代码到 `api/gen/user/v1`，修改后执行 `task proto`）。
服务名草案中的 `service User` 与 `message User` 同名（proto3 禁止），已定为 `service UserService`。

> 接口已按 OPAQUE 落地实现更新（注册/登录/改密多轮）；完整消息字段以 `api/proto/user/v1/user.proto` 为准，设计见上文「端到端加密认证」与 [docs/e2ee.md](../../../docs/e2ee.md)。

### Proto 草案

> 已按落地实现更新；完整消息字段见 `api/proto/user/v1/user.proto`（`task proto` 生成）。

```protobuf
service UserService {
  rpc SendEmailCode(SendEmailCodeRequest) returns (SendEmailCodeResponse);
  // 注册两轮：第一轮验码 + 返回 RegistrationResponse，第二轮提交 Record + 密钥材料
  rpc RegisterStart(RegisterStartRequest) returns (RegisterStartResponse);
  rpc RegisterFinish(RegisterFinishRequest) returns (RegisterFinishResponse);
  // 登录两轮：KE1 -> KE2（未知邮箱伪记录），KE3 -> 双 token + key bundle 密文
  rpc LoginStart(LoginStartRequest) returns (LoginStartResponse);
  rpc LoginFinish(LoginFinishRequest) returns (LoginFinishResponse);
  // 改密三轮：旧密码 KE -> 新密码注册 -> 提交新 Record/key bundle
  rpc ChangePasswordStart(ChangePasswordStartRequest) returns (ChangePasswordStartResponse);
  rpc ChangePasswordFinish(ChangePasswordFinishRequest) returns (ChangePasswordFinishResponse);
  rpc ChangePasswordCommit(ChangePasswordCommitRequest) returns (ChangePasswordCommitResponse);
  rpc Refresh(RefreshRequest) returns (RefreshResponse);
  rpc GetUser(GetUserRequest) returns (GetUserResponse);
  // 待实现（「忘记密码接口」「登录设备管理接口」）：ResetPassword / ListSessions / RevokeSession
}
```

### 约束与错误码

> 错误码统一定义与映射见 [pkg/errcode](../../../pkg/errcode/README.md)（业务码号表为唯一号源），服务内不自行定义（含防枚举覆盖错误）。

| RPC | 约束 | 错误码（业务码见 [pkg/errcode 号表](../../../pkg/errcode/README.md)） |
|-----|------|--------|
| SendEmailCode | 邮箱格式、scene 合法、发送限频（60s） | `InvalidArgument` 参数不合法（40000）；`ResourceExhausted` 触发限频（42901 发送过于频繁） |
| RegisterStart | 先验验证码（TTL 5 分钟 / 一次性 / 失败 5 次作废）再查邮箱；RegistrationRequest 结构合法 | `InvalidArgument` 参数/报文不合法（40000 / 40007）；`Unauthenticated` 验证码无效（40106）；`AlreadyExists` 邮箱已注册（40901） |
| RegisterFinish | 待定态有效（10 分钟）、RegistrationRecord 合法、密钥材料字段齐全 | `InvalidArgument`（40000 / 40007 / 40008）；`Aborted` 注册待定态过期（40902）；`AlreadyExists` 邮箱已注册（40901） |
| LoginStart / LoginFinish | 邮箱不存在返回伪 KE2；KE3 失败统一 `Unauthenticated`；同邮箱 15 分钟内 10 次尝试后退避 | `InvalidArgument` 报文不合法（40007）；`Unauthenticated`（40101 / 40107）；`FailedPrecondition` 用户被禁用（41201）；`ResourceExhausted` 失败次数过多（42902） |
| Refresh | token 过期 / 无效（含轮换后旧 token 复用，按无效拒绝） | `Unauthenticated`（40102 无效 / 40103 已过期） |
| GetUser | 目标不存在 | `NotFound`（40401 用户不存在） |
| ChangePasswordStart/Finish/Commit | user_xid 由 Gateway 注入；票据绑定用户、5 分钟一次性；提交的长期身份公钥必须与库中一致 | `InvalidArgument`（40000 / 40007 / 40008）；`Unauthenticated` 票据失效（40108）或旧密码错误（40104）；用户不存在按 40105 |
| ResetPassword | 验证码有效、新密码 8-64 字符 | `InvalidArgument`（40000）；`Unauthenticated` 验证码无效（40106，「忘记密码接口」） |
| ListSessions / RevokeSession | user_xid 由 Gateway 注入；session_xid 需归属该用户 | `InvalidArgument`（40000）；`NotFound` 会话不存在（「登录设备管理接口」，实现时登记号表取号） |

- Login 不区分「邮箱不存在」与「密码错误」，防止账号枚举；Register / ResetPassword 同样不回传「邮箱是否已注册」等可枚举信息
- 所有接口错误细节只写日志，不回传内部信息（与 vector-store 约定一致）

## 数据存储

### 迁移文件位置

`pkg/db/migrations/ganrag_user/`（数据库基础设施集中于全局包 `pkg/db`，遵循「每个服务一个 schema、一套独立迁移」，库名即子目录名）：

```
pkg/db/migrations/ganrag_user/
├── 0001_users.up.sql
├── 0001_users.down.sql
├── 0002_sessions.up.sql
├── 0002_sessions.down.sql
├── 0003_user_follows.up.sql
├── 0004_xid_prefix.up.sql
├── 0005_reference_xids.up.sql
├── 0006_user_e2ee.up.sql
└── 0007_drop_users_password_hash.up.sql
```

**执行方式**：由 `pkg/db` 执行 `migrate.Up`（服务启动时按配置 `database.auto_migrate`，默认 `true`，迁移失败则拒绝启动；亦可用 `task db-up` 手动同步）。所有服务共用一个 MySQL 实例、各自独立的 migration 子目录。修改 SQL 前必须先 `task db-status` 查看当前版本（见根 AGENTS.md「SQL 迁移修改规范」）。

### 表结构（当前定稿）

> **建表迁移已交付**（2026-10-15 基线 + 2026-10-18 引用 xid 对齐，0001-0005，含 xid；旧 `refresh_tokens` 及其物理外键随重写消除，见 [docs/fix.md](../../../docs/fix.md) `FIX-001`）；代码适配见 [docs/todo.md](../../../docs/todo.md) 「users 相关代码适配」 / 「会话模型代码适配」 / 「对外接口 xid」。完整 DDL 与字段/索引表见 [docs/database.md](../../../docs/database.md)；设计决策见 [docs/data-model.md](../../../docs/data-model.md)「ganrag_user」。

```sql
-- users：用户账号（「users 相关代码适配」 改造：add email + uk_users_email、drop uk_users_username、drop nickname）
CREATE TABLE users (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  email         VARCHAR(254) NOT NULL,             -- 登录标识（登录/找回密码）
  username      VARCHAR(64)  NOT NULL DEFAULT '',  -- 展示名，可重复、可不填
  status        TINYINT      NOT NULL DEFAULT 1,   -- 1 正常 0 禁用
  created_at    DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at    DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  UNIQUE KEY uk_users_email (email)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- sessions：登录会话（「会话模型代码适配」 新建，替代 refresh_tokens；每设备一行）
CREATE TABLE sessions (
  id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id        BIGINT UNSIGNED NOT NULL,          -- 逻辑引用 users.id（同服务）
  user_xid       VARCHAR(32)      NOT NULL DEFAULT '', -- 用户 usr_<xid> 全串（同服务冗余）
  device_id      VARCHAR(64)  NOT NULL,             -- 设备码（服务端生成/核对，见 docs/data-model.md「设备标识（device_id）口径」）
  device_info    VARCHAR(255) NOT NULL DEFAULT '',  -- 设备信息（UA/平台摘要，设备列表展示）
  token_hash     CHAR(64)     NOT NULL,             -- 当前 refresh token 的 SHA-256，轮换原地更新
  expires_at     DATETIME     NOT NULL,
  revoked_at     DATETIME     NULL,                 -- NULL=在线；非 NULL=登出/被踢
  last_active_at DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
  created_at     DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  UNIQUE KEY uk_sessions_token_hash (token_hash),
  UNIQUE KEY uk_sessions_user_device (user_id, device_id),
  KEY idx_sessions_user_id (user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- user_e2ee：OPAQUE 认证记录与 E2EE 密钥材料（0006 新建；完整 DDL 见 docs/database.md）
-- 每用户一行；服务器只存密文与公开材料，不解析 key_bundle/recovery_bundle 内容。
```

### 读写行为

- **登录 / 刷新**：单条唯一索引查询，无慢路径
- **登录建会话**：按 `(user_id, device_id)` upsert `sessions` 行（同设备重登覆盖旧会话，`token_hash` 换新、`revoked_at` 清空）
- **设备 ID 下发（方案 A）**：`device_id` 服务端生成/核对（取值优先级：请求体 > Gateway `did` cookie > 服务端生成 `dev_<xid>`（`pkg/eid`））；Gateway 登录成功后 `Set-Cookie: did=<device_id>`（HttpOnly，Max-Age 1 年，每次登录续期），登录响应 `device_id` 回填供前端存 localStorage；完整口径见 [docs/data-model.md](../../../docs/data-model.md)「设备标识（device_id）口径」
- **refresh 轮换**：原地更新 `token_hash` 与 `last_active_at`；**不做重用检测**，旧 token 复用按无效拒绝（`ErrRefreshNotFound` → `Unauthenticated`）
- **过期清理**：登录 / 刷新时顺带删除该用户已过期 `sessions` 行（惰性清理，无需定时任务）
- **改密**：事务内替换 `user_e2ee.opaque_record` + `key_bundle`（`recovery_*` 不变）并删除该用户全部 `sessions` 行；找回密码 / 恢复码重置待实现
- **踢设备 / 登出**：置 `revoked_at`（行保留供列表展示）；设备列表默认只返回在线行
- **邮箱验证码**：存 Redis（不建表），key `user:email_code:<scene>:<email>`（scene：`register` / `reset_password`），value 为验证码 SHA-256 哈希，TTL 5 分钟；验证成功即 DEL、失败 5 次作废（辅助计数键 `user:email_code_tries:<scene>:<email>`）；发送限频 `user:email_code_limit:<email>`（TTL 60s，不分场景）

## 配置

`configs/config.yaml`：

```yaml
server:
  host: "0.0.0.0"   # gRPC 监听地址
  port: 50051       # gRPC 监听端口

database:
  host: "127.0.0.1"
  port: 3306
  user: "ganrag"
  password: ""            # 建议用 GANRAG_DATABASE_PASSWORD 环境变量覆盖，不落配置文件
  dbname: "ganrag_user"
  max_open_conns: 20
  max_idle_conns: 5
  conn_max_lifetime: "30m"
  auto_migrate: true      # 启动时执行 migrate.Up

jwt:
  secret: ""              # 必填，建议 GANRAG_JWT_SECRET 环境变量注入（.env 已 gitignore）
  issuer: "ganrag"
  access_ttl: "15m"
  refresh_ttl: "168h"     # 7 天

redis:
  host: "127.0.0.1"
  port: 6379
  password: ""            # 建议 GANRAG_REDIS_PASSWORD 环境变量覆盖
  db: 0

mail:
  host: ""                # SMTP 服务器；为空即 dev 降级（验证码写日志，仅限本地开发）
  port: 587               # SMTP 端口（587 STARTTLS）
  username: ""            # SMTP 账号（建议 GANRAG_MAIL_USERNAME 环境变量覆盖）
  password: ""            # SMTP 密码（建议 GANRAG_MAIL_PASSWORD 环境变量覆盖）
  from: ""                # 发件人地址（mail.host 已配置时必填）

log:
  output: "both"          # console | file | both
  level: "info"           # debug | info | warn | error
  format: "text"          # json | text
  directory: "./logs"
```

- 配置由公共包 `pkg/config` 读取，环境变量统一读**仓库根 `.env`**（启动自动加载，`-env` 可显式覆盖），所有配置项可用 `GANRAG_` 前缀环境变量覆盖（嵌套用下划线）
- `jwt.secret` 为空时启动报错——不做硬编码默认值

## 基础设施：MySQL 部署

**方案：仓库根目录 `docker-compose.yml` 统一编排**（不放 user 服务内，MySQL 是 user / repository 等多个服务共享的基础设施）：

```yaml
services:
  mysql:
    image: mysql:8.0
    container_name: ganrag-mysql
    # 端口 3306、root/应用密码走环境变量（.env，已 gitignore）
    # 数据卷 mysql-data 持久化，healthcheck: mysqladmin ping
    # 加入 ganrag 网络，应用侧用容器名 ganrag-mysql 访问
  redis:
    image: redis:7
    container_name: ganrag-redis
    # 端口 6379、密码走环境变量；验证码类数据可不做持久化
    # 加入 ganrag 网络，应用侧用容器名 ganrag-redis 访问
```

- 根 `Taskfile.yml` 新增任务：`task infra`（启动）、`task infra-down`（停止）；compose 与各服务脚本相互独立
- **Redis 用途**：邮箱验证码（注册 / 找回密码，「Redis 与邮箱验证码」）；限流、会话黑名单、缓存等其他用途暂不使用（YAGNI）。key 规范见根 AGENTS.md「Redis Key 规范」；连接统一由公共包 `pkg/redis` 提供（`Config` / `Open` / `Close`，各服务缓存用途复用同一入口）
- 应用库 `ganrag_user`（后续 repository 服务建 `ganrag_repository`）由迁移首次执行时创建

## 端口规划（全局）

| 服务 | 端口 | 协议 | 状态 |
|------|------|------|------|
| gateway | 8080 | HTTP | 已实现（2026-10-11） |
| user | 50051 | gRPC | 已实现（2026-10-09） |
| repository | 50052 | gRPC | 未实现 |
| vector-store | 50053 | gRPC | 已实现 |
| ai | 50055 | gRPC | 未实现 |

> 原 file-store（50054）已随 2026-10-17 架构迁移移除（对象存储改用 Garage，见 [repository 架构文档](../../repository/docs/architecture.md)）。

## 目录结构

```
service/user/
├── cmd/server/              # 服务入口（配置加载、日志初始化、数据库与迁移、优雅退出）
├── cmd/keygen/              # 生成 OPAQUE 服务端密钥材料（写入 GANRAG_OPAQUE_KEY_MATERIAL）
├── configs/config.yaml      # 默认配置（database 段结构由 pkg/db.Config 定义）
├── docs/architecture.md     # 本文档
├── internal/
│   ├── config/              # 配置结构、校验（jwt.secret 必填校验，database 复用 pkg/db.Config）
│   ├── store/               # 用户与会话 sessions 业务查询（基于 pkg/db 生成的 query 包）
│   ├── auth/                # OPAQUE 协议封装、JWT 签发、refresh token 生成与哈希、验证码生成校验
│   └── server/              # gRPC handler 与错误码映射、服务生命周期
└── scripts/                 # 本服务构建与运行脚本（沿用既有约定）
```

数据库相关（表结构 SQL、迁移执行、gorm gen 生成的 model/query）统一在仓库全局包 `pkg/db/`，本服务通过 `import pkg/db` 与 `pkg/db/query/ganrag_user` 使用。

## 实现状态

> 已实现（2026-10-09）：proto、配置、迁移、store/auth/handler、单元测试（SQLite）与端到端冒烟（grpcurl）均完成；`Taskfile.yml` 端口已填 50051。
>
> **待实施（本文档已按新设计更新）**：邮箱登录标识 + sessions 会话模型 + 找回密码 + 设备管理。
> Redis 邮箱验证码 + 邮件发送通道已实现（2026-10-17：`pkg/redis` 连接包、`internal/auth/emailcode.go` / `mailer.go`、`SendEmailCode` RPC 与网关 `POST /api/v1/auth/email-code`；SMTP 未配置时验证码降级写日志，仅限本地开发）。
> 建表迁移已交付（2026-10-15 基线 + 2026-10-18 引用 xid 对齐，`pkg/db/migrations/ganrag_user/0001-0005`）；剩余代码适配与功能跟踪见 [docs/fix.md](../../../docs/fix.md) `FIX-001` 与 [docs/todo.md](../../../docs/todo.md) 「users 相关代码适配」至「对外接口 xid」。
> **OPAQUE 认证（2026-12-05 已落地）**：注册/登录两轮 + 改密三轮、`user_e2ee` 迁移、删除 bcrypt、Gateway 多轮路由、Redis 短态与登录失败退避均已完成（[docs/fix.md](../../../docs/fix.md) `FIX-027`）。
> **未实现**：忘记密码 / 恢复码重置（[docs/todo.md](../../../docs/todo.md)「E2EE 重置密码恢复码」「忘记密码接口」）、浏览器端密钥栈（「浏览器端 E2EE 密钥栈」）。
