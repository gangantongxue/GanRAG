// Package server 提供 User 服务的 gRPC handler 与服务端生命周期封装
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"
	"unicode/utf8"

	userv1 "github.com/gangantongxue/GanRAG/api/gen/user/v1"
	dbmodel "github.com/gangantongxue/GanRAG/pkg/db/model/ganrag_user"
	"github.com/gangantongxue/GanRAG/pkg/eid"
	"github.com/gangantongxue/GanRAG/pkg/errcode"
	"github.com/gangantongxue/GanRAG/service/user/internal/auth"
	"github.com/gangantongxue/GanRAG/service/user/internal/config"
	"github.com/gangantongxue/GanRAG/service/user/internal/store"

	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
)

// 展示名约束：可空，非空时 ≤64 字符（不限字符集，仅展示用途）
const maxUsernameLen = 64

// OPAQUE 报文长度上限（防畸形输入/DoS；实测报文远小于此值）
const (
	maxOpaqueRegistrationLen = 128 // RegistrationRequest/Response（单个椭圆曲线点）
	maxOpaqueRecordLen       = 512 // RegistrationRecord（公钥 + masking key + Envelope）
	maxOpaqueKE1Len          = 512 // KE1（blinded message + nonce + key share）
	maxOpaqueKE3Len          = 64  // KE3（仅 client MAC）
	maxKeyBundleLen          = 256 // key bundle / recovery bundle 密文
	keyBundleNonceLen        = 12  // AES-256-GCM nonce
	recoverySaltLen          = 16  // 恢复码 KDF 盐
	longTermPublicKeyLen     = 32  // Ed25519 / X25519 公钥
)

// 上下文相关业务错误：同一个 store 哨兵错误在不同 RPC 有不同对外契约时的覆盖值
// （如登录防账号枚举）。错误码统一由 pkg/errcode 定义，不要在服务内另行发明映射。
var (
	// errInvalidCredentials 登录失败（邮箱不存在与密码错误同消息，防账号枚举）
	errInvalidCredentials = errcode.New(errcode.CodeUserInvalidCredentials, codes.Unauthenticated, "邮箱或密码错误")
	// errAuthFailed 改密时 token 中的用户已失效（凭证陈旧），统一按认证失败处理
	errAuthFailed = errcode.New(errcode.CodeUserAuthFailed, codes.Unauthenticated, "认证失败")
	// errTokenInvalid refresh token 无效（伪造 / 已失效 / 关联用户不存在，不区分细节防探测）
	errTokenInvalid = errcode.New(errcode.CodeUserTokenInvalid, codes.Unauthenticated, "refresh token 无效")
	// errTokenExpired refresh token 自然过期
	errTokenExpired = errcode.New(errcode.CodeUserTokenExpired, codes.Unauthenticated, "refresh token 已过期")
	// errOldPasswordWrong 改密时旧密码错误
	errOldPasswordWrong = errcode.New(errcode.CodeUserOldPasswordWrong, codes.Unauthenticated, "旧密码错误")
	// errUserDisabled 账号被禁用
	errUserDisabled = errcode.New(errcode.CodeUserDisabled, codes.FailedPrecondition, "账号已被禁用")
	// errLoginStateInvalid OPAQUE 登录短态缺失/过期/已使用
	errLoginStateInvalid = errcode.New(errcode.CodeUserLoginStateInvalid, codes.Unauthenticated, "登录会话已失效，请重新登录")
	// errRegisterExpired 注册待定态缺失/过期
	errRegisterExpired = errcode.New(errcode.CodeUserRegisterExpired, codes.Aborted, "注册会话已过期，请重新获取验证码")
	// errChangeTicketInvalid 改密票据缺失/过期/阶段不符
	errChangeTicketInvalid = errcode.New(errcode.CodeUserChangeTicketInvalid, codes.Unauthenticated, "改密会话已失效，请重新验证")
	// errLoginLocked 同邮箱登录失败次数过多（在线爆破退避）
	errLoginLocked = errcode.New(errcode.CodeUserLoginLocked, codes.ResourceExhausted, "登录失败次数过多，请稍后再试")
	// errKeyMaterialInvalid E2EE 密钥材料字段不合法
	errKeyMaterialInvalid = errcode.New(errcode.CodeUserKeyMaterialInvalid, codes.InvalidArgument, "密钥材料不合法")
	// errOpaqueMessage OPAQUE 认证报文不合法（长度/编码/曲线点）
	errOpaqueMessage = auth.ErrOpaqueMessage
)

// Handler 实现 userv1.UserServiceServer
type Handler struct {
	userv1.UnimplementedUserServiceServer
	st     *store.Store     // 数据访问层
	jwt    config.JWTConfig // 双 token 签发配置
	codes  *auth.EmailCode  // 邮箱验证码组件（Redis）
	mailer *auth.Mailer     // 验证码邮件发送通道
	opaque *auth.Opaque     // OPAQUE 协议封装
	rdb    *redis.Client    // Redis（OPAQUE 注册待定态/登录短态/改密票据/失败计数）
	log    *slog.Logger     // 日志（错误细节只写日志，不回传内部信息）
}

// NewHandler 创建 gRPC handler
//
// 参数：
//   - st: 数据访问层
//   - jwt: JWT 签发配置
//   - codes: 邮箱验证码组件
//   - mailer: 验证码邮件发送通道
//   - opaque: OPAQUE 服务端封装
//   - rdb: Redis 客户端（与验证码组件同实例，用于认证短态）
//   - log: 日志实例
//
// 返回：
//   - *Handler: handler 实例
func NewHandler(st *store.Store, jwt config.JWTConfig, codes *auth.EmailCode, mailer *auth.Mailer,
	opaque *auth.Opaque, rdb *redis.Client, log *slog.Logger) *Handler {
	return &Handler{st: st, jwt: jwt, codes: codes, mailer: mailer, opaque: opaque, rdb: rdb, log: log}
}

// SendEmailCode 发送邮箱验证码（注册 / 找回密码）
//
// 防枚举：正常路径一律返回空响应，不回传是否已注册等细节。
// 错误码：InvalidArgument 邮箱 / 场景不合法；ResourceExhausted 触发 60s 发送限频。
func (h *Handler) SendEmailCode(ctx context.Context, req *userv1.SendEmailCodeRequest) (*userv1.SendEmailCodeResponse, error) {
	email := auth.NormalizeEmail(req.Email)
	if !auth.ValidEmail(email) {
		return nil, errcode.InvalidArgument("邮箱格式不正确")
	}
	if !auth.ValidScene(req.Scene) {
		return nil, errcode.InvalidArgument("验证码场景不合法")
	}

	// 生成并落 Redis（限频占用失败即拒绝），明文码只进邮件通道
	code, err := h.codes.Issue(ctx, req.Scene, email)
	if err != nil {
		return nil, errcode.Status(h.log, "SendEmailCode", err)
	}
	if err := h.mailer.SendCode(email, req.Scene, code); err != nil {
		// 邮件通道失败：内部细节只写日志，对外统一 Internal
		return nil, errcode.Status(h.log, "SendEmailCode/发送邮件", err)
	}
	return &userv1.SendEmailCodeResponse{}, nil
}

// Refresh 轮换 token 对：签发新 access + 新 refresh，sessions.token_hash 原地更新
//
// 不做重用检测：轮换后旧 token 哈希不再命中，按无效拒绝（最简语义，已裁决）。
// 错误码：Unauthenticated 过期 / 失效 / 伪造；FailedPrecondition 用户被禁用。
func (h *Handler) Refresh(ctx context.Context, req *userv1.RefreshRequest) (*userv1.RefreshResponse, error) {
	if req.RefreshToken == "" {
		return nil, errcode.InvalidArgument("refresh token 不能为空")
	}

	// ErrSessionNotFound 由 errcode.Status 自动映射 Unauthenticated + "refresh token 无效"
	sess, err := h.st.GetSessionByTokenHash(ctx, auth.HashRefreshToken(req.RefreshToken))
	if err != nil {
		return nil, errcode.Status(h.log, "Refresh/查询会话", err)
	}
	// 自然过期或已吊销（踢设备）：正常拒绝（惰性清理交由该用户下次登录/刷新时执行）
	if !sess.ExpiresAt.After(time.Now()) {
		return nil, errTokenExpired
	}
	if sess.RevokedAt != nil {
		return nil, errTokenInvalid
	}

	u, err := h.st.GetUserByID(ctx, sess.UserID)
	if err != nil {
		// 覆盖 NotFound 契约：关联用户已不存在时，对外仍按 token 无效处理
		if errors.Is(err, store.ErrUserNotFound) {
			return nil, errTokenInvalid
		}
		return nil, errcode.Status(h.log, "Refresh/查询用户", err)
	}
	if u.Status == store.StatusDisabled {
		return nil, errUserDisabled
	}

	// 生成新 token 对（不落库），原地轮换会话行（并发轮换兜底按无效拒绝）
	pair, err := h.newPair(u)
	if err != nil {
		return nil, err
	}
	if err := h.st.RotateSession(ctx, sess, auth.HashRefreshToken(pair.refresh), time.Now().Add(h.jwt.RefreshTTL)); err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			return nil, errTokenInvalid
		}
		return nil, errcode.Status(h.log, "Refresh/轮换 token", err)
	}

	return &userv1.RefreshResponse{
		AccessToken:      pair.access,
		RefreshToken:     pair.refresh,
		AccessExpiresIn:  int64(h.jwt.AccessTTL.Seconds()),
		RefreshExpiresIn: int64(h.jwt.RefreshTTL.Seconds()),
	}, nil
}

// GetUser 按 xid 查询用户信息（供 Gateway / 其他服务调用）
//
// 错误码：InvalidArgument xid 缺失或不合法；NotFound 目标不存在。
func (h *Handler) GetUser(ctx context.Context, req *userv1.GetUserRequest) (*userv1.GetUserResponse, error) {
	if !eid.Match(req.Xid, eid.User) {
		return nil, errcode.InvalidArgument("用户标识不合法")
	}
	// ErrUserNotFound 由 errcode.Status 自动映射 NotFound + "用户不存在"
	u, err := h.st.GetUserByXID(ctx, req.Xid)
	if err != nil {
		return nil, errcode.Status(h.log, "GetUser", err)
	}
	return &userv1.GetUserResponse{User: userToProto(u)}, nil
}

// tokenPair 新签发的双 token
type tokenPair struct {
	access  string // JWT access token
	refresh string // 不透明 refresh token 明文（只返回一次，库存哈希）
}

// newPair 为用户生成 access + refresh token 对（纯生成，不落库）
//
// 落库路径由调用方选择：登录用 UpsertSession，刷新用 RotateSession（原地轮换）。
// 返回的 error 已映射为 gRPC status 错误，调用方可直接回传。
func (h *Handler) newPair(u *dbmodel.User) (*tokenPair, error) {
	refresh, err := auth.NewRefreshToken()
	if err != nil {
		return nil, errcode.Status(h.log, "生成 refresh token", err)
	}
	access, err := auth.IssueAccessToken(h.jwt.Secret, h.jwt.Issuer, h.jwt.AccessTTL, u.Xid, u.Username)
	if err != nil {
		return nil, errcode.Status(h.log, "签发 access token", err)
	}
	return &tokenPair{access: access, refresh: refresh}, nil
}

// newStateID 生成一次性认证短态 ID（注册 / 登录 / 改密票据）
//
// 仅作 Redis key 标识，不是业务实体，故用 16 字节随机数的十六进制（32 字符）。
func newStateID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// validUsername 校验展示名：可空，非空时 ≤64 字符
func validUsername(s string) bool {
	return utf8.RuneCountInString(s) <= maxUsernameLen
}

// maxDeviceIDLen 设备码最大长度（对应 sessions.device_id VARCHAR(64)）
const maxDeviceIDLen = 64

// maxDeviceInfoLen 设备信息最大长度（对应 sessions.device_info VARCHAR(255)）
const maxDeviceInfoLen = 255

// validDeviceID 校验设备码格式：1-64 位 [A-Za-z0-9_-]（data-model.md「设备标识（device_id）口径」）
//
// 不合法值不报错，由调用方换服务端生成，避免设备字段问题阻断登录。
func validDeviceID(s string) bool {
	if len(s) == 0 || len(s) > maxDeviceIDLen {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// truncateDeviceInfo 设备信息截断到 255 字符（按字符数，与 VARCHAR(255) 口径一致）
func truncateDeviceInfo(s string) string {
	r := []rune(s)
	if len(r) > maxDeviceInfoLen {
		return string(r[:maxDeviceInfoLen])
	}
	return s
}

// userToProto 数据模型转 proto 消息（对外标识用 xid 全串，自增 id 不出服务）
func userToProto(u *dbmodel.User) *userv1.User {
	return &userv1.User{
		Xid:           u.Xid,
		Email:         u.Email,
		Username:      u.Username,
		Status:        u.Status,
		CreatedAtUnix: u.CreatedAt.Unix(),
		UpdatedAtUnix: u.UpdatedAt.Unix(),
	}
}

// validateKeyBundle 校验客户端上传的 E2EE 密钥材料字段（服务器不解析密文，只校验结构）
//
// requireRecovery 为 true 时要求恢复码包装字段齐全（注册）；改密沿用旧恢复码，不要求。
func validateKeyBundle(k *userv1.E2EEKeyBundle, requireRecovery bool) error {
	if k == nil {
		return errKeyMaterialInvalid
	}
	if n := len(k.KeyBundle); n == 0 || n > maxKeyBundleLen {
		return errKeyMaterialInvalid
	}
	if len(k.KeyBundleNonce) != keyBundleNonceLen {
		return errKeyMaterialInvalid
	}
	if k.KeyBundleVersion == 0 {
		return errKeyMaterialInvalid
	}
	if len(k.Ed25519PublicKey) != longTermPublicKeyLen || len(k.X25519PublicKey) != longTermPublicKeyLen {
		return errKeyMaterialInvalid
	}
	if !requireRecovery {
		return nil
	}
	if n := len(k.RecoveryBundle); n == 0 || n > maxKeyBundleLen {
		return errKeyMaterialInvalid
	}
	if len(k.RecoveryNonce) != keyBundleNonceLen {
		return errKeyMaterialInvalid
	}
	if len(k.RecoverySalt) != recoverySaltLen {
		return errKeyMaterialInvalid
	}
	if k.RecoveryVersion == 0 {
		return errKeyMaterialInvalid
	}
	return nil
}
