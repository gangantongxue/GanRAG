// 登录：OPAQUE 两轮流程（LoginStart → LoginFinish）
//
// 第一轮按邮箱取 RegistrationRecord 生成 KE2；邮箱不存在时用伪记录（临时 xid）返回
// 结构合法的 KE2，防账号枚举（docs/e2ee.md §7）。第二轮校验 KE3 后签发双 token。
package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	userv1 "github.com/gangantongxue/GanRAG/api/gen/user/v1"
	"github.com/gangantongxue/GanRAG/pkg/eid"
	"github.com/gangantongxue/GanRAG/pkg/errcode"
	"github.com/gangantongxue/GanRAG/service/user/internal/auth"
	"github.com/gangantongxue/GanRAG/service/user/internal/store"

	"github.com/redis/go-redis/v9"
)

// 登录相关参数（与 docs/e2ee.md §7.1 一致）
const (
	opaqueLoginTTL   = 2 * time.Minute  // 登录短态有效期（KE1 → KE3 窗口）
	loginFailWindow  = 15 * time.Minute // 失败计数窗口
	loginFailMax     = 10               // 同邮箱窗口内最大失败次数
	loginFailKeyPre  = "user:opaque_fail:"
	loginStateKeyPre = "user:opaque_login:"
)

// loginStateKey 登录短态 Redis key
func loginStateKey(id string) string { return loginStateKeyPre + id }

// loginState Redis 暂存的登录上下文
//
// ClientMAC/SessionSecret 只在 KE3 校验前存在，校验完成即删除（一次性）。
type loginState struct {
	UserID        int64  `json:"user_id"` // 0 表示伪记录（邮箱不存在）
	Fake          bool   `json:"fake"`
	Email         string `json:"email"` // 归一后邮箱，失败计数与日志用
	ClientMAC     []byte `json:"client_mac"`
	SessionSecret []byte `json:"session_secret"`
}

// loginFailKey 登录失败计数 key（邮箱哈希，避免明文邮箱进入 Redis key）
func loginFailKey(email string) string {
	sum := sha256.Sum256([]byte(email))
	return loginFailKeyPre + hex.EncodeToString(sum[:])
}

// checkLoginLocked 查询同邮箱失败计数，超阈值返回 errLoginLocked
func (h *Handler) checkLoginLocked(ctx context.Context, email string) error {
	n, err := h.rdb.Get(ctx, loginFailKey(email)).Int()
	if errors.Is(err, redis.Nil) {
		return nil
	}
	if err != nil {
		// Redis 异常不阻断登录（限流为防护增强，非正确性依赖）
		h.log.Warn("LoginStart/读取失败计数失败", "err", err)
		return nil
	}
	if n >= loginFailMax {
		return errLoginLocked
	}
	return nil
}

// markLoginAttempt 记录一次登录尝试（首次设置窗口 TTL；成功登录后清零）
func (h *Handler) markLoginAttempt(ctx context.Context, email string) {
	key := loginFailKey(email)
	n, err := h.rdb.Incr(ctx, key).Result()
	if err != nil {
		h.log.Warn("记录登录失败次数失败", "err", err)
		return
	}
	if n == 1 {
		if err := h.rdb.Expire(ctx, key, loginFailWindow).Err(); err != nil {
			h.log.Warn("设置登录失败计数 TTL 失败", "err", err)
		}
	}
}

// clearLoginFailed 登录成功后清零失败计数
func (h *Handler) clearLoginFailed(ctx context.Context, email string) {
	if err := h.rdb.Del(ctx, loginFailKey(email)).Err(); err != nil {
		h.log.Warn("清零登录失败计数失败", "err", err)
	}
}

// LoginStart 登录第一轮：提交 KE1，返回 KE2 与一次性 login_id
//
// 邮箱不存在时返回伪记录 KE2（client_identity 为临时 xid），不泄露账号是否存在。
// 错误码：InvalidArgument 参数/报文不合法；ResourceExhausted 失败次数超限。
func (h *Handler) LoginStart(ctx context.Context, req *userv1.LoginStartRequest) (*userv1.LoginStartResponse, error) {
	email := auth.NormalizeEmail(req.Email)
	if !auth.ValidEmail(email) {
		return nil, errcode.InvalidArgument("邮箱格式不正确")
	}
	if n := len(req.Ke1); n == 0 || n > maxOpaqueKE1Len {
		return nil, errOpaqueMessage
	}
	if err := h.checkLoginLocked(ctx, email); err != nil {
		return nil, err
	}
	// 每次 LoginStart 计一次尝试：每次猜测都必须走一轮 KE1/KE2，起点计数即可限速在线爆破
	h.markLoginAttempt(ctx, email)

	var (
		userID int64
		credID string
		record []byte
		fake   bool
	)
	u, err := h.st.GetUserByEmail(ctx, email)
	switch {
	case err == nil:
		e, e2eeErr := h.st.GetE2EEByUserID(ctx, u.ID)
		if e2eeErr != nil {
			// 数据不一致：按伪记录处理（不签发 token），并留日志
			h.log.Error("LoginStart/用户缺少认证材料", "user_xid", u.Xid, "err", e2eeErr)
			fake = true
		} else {
			userID = u.ID
			credID = u.Xid
			record = e.OpaqueRecord
			// 套件不一致直接拒绝（客户端必须使用同一套件重新注册）
			if e.OpaqueSuite != h.opaque.Suite() {
				h.log.Error("LoginStart/套件不一致", "user_xid", u.Xid, "suite", e.OpaqueSuite)
				fake = true
			}
		}
	case errors.Is(err, store.ErrUserNotFound):
		fake = true
	default:
		return nil, errcode.Status(h.log, "LoginStart/查询用户", err)
	}
	if fake {
		userID = 0
		credID = eid.New(eid.User) // 临时身份，仅用于本次伪记录
		record = nil
	}

	ke2, clientMAC, sessionSecret, err := h.opaque.LoginStart(req.Ke1, record, credID)
	if err != nil {
		// 报文不合法属客户端问题；协议失败按凭证错误处理（不细分，防探测）
		if errors.Is(err, auth.ErrOpaqueMessage) {
			return nil, errcode.Status(h.log, "LoginStart/GenerateKE2", err)
		}
		h.log.Warn("LoginStart/协议失败", "err", err)
		return nil, errInvalidCredentials
	}

	loginID, err := newStateID()
	if err != nil {
		return nil, errcode.Status(h.log, "LoginStart/生成短态 ID", err)
	}
	raw, err := json.Marshal(loginState{
		UserID: userID, Fake: fake, Email: email,
		ClientMAC: clientMAC, SessionSecret: sessionSecret,
	})
	if err != nil {
		return nil, errcode.Status(h.log, "LoginStart/序列化短态", err)
	}
	if err := h.rdb.Set(ctx, loginStateKey(loginID), raw, opaqueLoginTTL).Err(); err != nil {
		return nil, errcode.Status(h.log, "LoginStart/写入短态", err)
	}

	return &userv1.LoginStartResponse{
		LoginId:        loginID,
		Ke2:            ke2,
		ClientIdentity: credID,
		ServerIdentity: string(h.opaque.ServerIdentity()),
		OpaqueSuite:    h.opaque.Suite(),
	}, nil
}

// LoginFinish 登录第二轮：提交 KE3，校验通过后签发双 token 并返回密钥材料密文
//
// 错误码：InvalidArgument 参数不合法；Unauthenticated 短态失效或凭证错误；
// FailedPrecondition 账号被禁用；ResourceExhausted 失败次数超限。
func (h *Handler) LoginFinish(ctx context.Context, req *userv1.LoginFinishRequest) (*userv1.LoginFinishResponse, error) {
	if req.LoginId == "" {
		return nil, errcode.InvalidArgument("登录会话不能为空")
	}
	if n := len(req.Ke3); n == 0 || n > maxOpaqueKE3Len {
		return nil, errOpaqueMessage
	}

	raw, err := h.rdb.Get(ctx, loginStateKey(req.LoginId)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, errLoginStateInvalid
	}
	if err != nil {
		return nil, errcode.Status(h.log, "LoginFinish/读取短态", err)
	}
	var state loginState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, errcode.Status(h.log, "LoginFinish/解析短态", err)
	}
	// 短态一次性：无论成功失败都删除
	defer func() {
		if err := h.rdb.Del(context.WithoutCancel(ctx), loginStateKey(req.LoginId)).Err(); err != nil {
			h.log.Warn("LoginFinish/删除短态失败", "err", err)
		}
	}()

	if state.Fake {
		return nil, errInvalidCredentials
	}

	if err := h.opaque.LoginFinish(req.Ke3, state.ClientMAC); err != nil {
		if errors.Is(err, auth.ErrOpaqueMessage) {
			return nil, errcode.Status(h.log, "LoginFinish/KE3 报文", err)
		}
		h.log.Warn("LoginFinish/KE3 校验失败", "err", err)
		return nil, errInvalidCredentials
	}

	u, err := h.st.GetUserByID(ctx, state.UserID)
	if err != nil {
		if errors.Is(err, store.ErrUserNotFound) {
			return nil, errInvalidCredentials
		}
		return nil, errcode.Status(h.log, "LoginFinish/查询用户", err)
	}
	if u.Status == store.StatusDisabled {
		return nil, errUserDisabled
	}
	e, err := h.st.GetE2EEByUserID(ctx, u.ID)
	if err != nil {
		return nil, errcode.Status(h.log, "LoginFinish/查询认证材料", err)
	}

	pair, err := h.newPair(u)
	if err != nil {
		return nil, err
	}
	// 设备 ID 方案 A：合法请求值则沿用，否则服务端生成 dev_<xid>；同设备重登 upsert 覆盖
	deviceID := req.DeviceId
	if !validDeviceID(deviceID) {
		deviceID = eid.New(eid.Device)
	}
	deviceInfo := truncateDeviceInfo(req.DeviceInfo)
	if err := h.st.UpsertSession(ctx, u.ID, u.Xid, deviceID, deviceInfo,
		auth.HashRefreshToken(pair.refresh), time.Now().Add(h.jwt.RefreshTTL)); err != nil {
		return nil, errcode.Status(h.log, "LoginFinish/建立会话", err)
	}
	h.clearLoginFailed(ctx, state.Email)

	return &userv1.LoginFinishResponse{
		User:             userToProto(u),
		AccessToken:      pair.access,
		RefreshToken:     pair.refresh,
		AccessExpiresIn:  int64(h.jwt.AccessTTL.Seconds()),
		RefreshExpiresIn: int64(h.jwt.RefreshTTL.Seconds()),
		DeviceId:         deviceID,
		KeyBundle:        e.KeyBundle,
		KeyBundleNonce:   e.KeyBundleNonce,
		KeyBundleVersion: uint32(e.KeyBundleVersion),
		Ed25519PublicKey: e.Ed25519PublicKey,
		X25519PublicKey:  e.X25519PublicKey,
		OpaqueSuite:      e.OpaqueSuite,
	}, nil
}
