// 注册：OPAQUE 两轮流程（RegisterStart → RegisterFinish）
//
// 第一轮校验邮箱验证码后生成待定态（Redis，不预建用户行，避免废弃注册占用邮箱唯一键）；
// 第二轮在同一事务内创建 users + user_e2ee（docs/e2ee.md §6）。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	userv1 "github.com/gangantongxue/GanRAG/api/gen/user/v1"
	dbmodel "github.com/gangantongxue/GanRAG/pkg/db/model/ganrag_user"
	"github.com/gangantongxue/GanRAG/pkg/eid"
	"github.com/gangantongxue/GanRAG/pkg/errcode"
	"github.com/gangantongxue/GanRAG/service/user/internal/auth"
	"github.com/gangantongxue/GanRAG/service/user/internal/store"

	"github.com/redis/go-redis/v9"
)

// opaqueRegisterTTL 注册待定态有效期（客户端需在此窗口内完成第二轮）
const opaqueRegisterTTL = 10 * time.Minute

// registerStateKey 注册待定态 Redis key（规范见根 AGENTS.md「Redis Key 规范」）
func registerStateKey(id string) string { return "user:opaque_register:" + id }

// registerState Redis 暂存的注册上下文（第二轮创建用户所需）
type registerState struct {
	Email    string `json:"email"`
	Xid      string `json:"xid"`
	Username string `json:"username"`
}

// RegisterStart 注册第一轮：校验验证码 + 生成用户 xid + 返回 OPAQUE RegistrationResponse
//
// 防枚举：先验验证码、后判邮箱唯一——未持码探测者只会得到「验证码无效」。
// 错误码：InvalidArgument 参数/报文不合法；Unauthenticated 验证码无效；
// AlreadyExists 邮箱已注册。
func (h *Handler) RegisterStart(ctx context.Context, req *userv1.RegisterStartRequest) (*userv1.RegisterStartResponse, error) {
	email := auth.NormalizeEmail(req.Email)
	if !auth.ValidEmail(email) {
		return nil, errcode.InvalidArgument("邮箱格式不正确")
	}
	if !validUsername(req.Username) {
		return nil, errcode.InvalidArgument("展示名不能超过 64 字符")
	}
	if n := len(req.RegistrationRequest); n == 0 || n > maxOpaqueRegistrationLen {
		return nil, errOpaqueMessage
	}

	// 先验验证码（一次性，成功即删），再判邮箱唯一
	if err := h.codes.Verify(ctx, auth.SceneRegister, email, req.Code); err != nil {
		return nil, errcode.Status(h.log, "RegisterStart/校验验证码", err)
	}
	if _, err := h.st.GetUserByEmail(ctx, email); err == nil {
		return nil, store.ErrEmailTaken
	} else if !errors.Is(err, store.ErrUserNotFound) {
		return nil, errcode.Status(h.log, "RegisterStart/查询邮箱", err)
	}

	xid := eid.New(eid.User)
	regResp, err := h.opaque.RegistrationResponse(req.RegistrationRequest, xid)
	if err != nil {
		return nil, errcode.Status(h.log, "RegisterStart/RegistrationResponse", err)
	}

	regID, err := newStateID()
	if err != nil {
		return nil, errcode.Status(h.log, "RegisterStart/生成待定态 ID", err)
	}
	raw, err := json.Marshal(registerState{Email: email, Xid: xid, Username: req.Username})
	if err != nil {
		return nil, errcode.Status(h.log, "RegisterStart/序列化待定态", err)
	}
	if err := h.rdb.Set(ctx, registerStateKey(regID), raw, opaqueRegisterTTL).Err(); err != nil {
		return nil, errcode.Status(h.log, "RegisterStart/写入待定态", err)
	}

	return &userv1.RegisterStartResponse{
		RegistrationId:       regID,
		RegistrationResponse: regResp,
		ClientIdentity:       xid,
		ServerIdentity:       string(h.opaque.ServerIdentity()),
		OpaqueSuite:          h.opaque.Suite(),
	}, nil
}

// RegisterFinish 注册第二轮：提交 RegistrationRecord 与密钥材料，事务创建账号
//
// 错误码：InvalidArgument 报文/密钥材料不合法；Aborted 待定态过期；AlreadyExists 邮箱已注册。
func (h *Handler) RegisterFinish(ctx context.Context, req *userv1.RegisterFinishRequest) (*userv1.RegisterFinishResponse, error) {
	if req.RegistrationId == "" {
		return nil, errcode.InvalidArgument("注册会话不能为空")
	}
	if err := validateKeyBundle(req.KeyBundle, true); err != nil {
		return nil, err
	}

	// 先取待定态：过期/已用的注册会话优先按「已过期」返回（比报文校验更贴近用户动作）
	raw, err := h.rdb.Get(ctx, registerStateKey(req.RegistrationId)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, errRegisterExpired
	}
	if err != nil {
		return nil, errcode.Status(h.log, "RegisterFinish/读取待定态", err)
	}
	var state registerState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, errcode.Status(h.log, "RegisterFinish/解析待定态", err)
	}

	if n := len(req.RegistrationRecord); n == 0 || n > maxOpaqueRecordLen {
		return nil, errOpaqueMessage
	}
	if err := h.opaque.ValidateRegistrationRecord(req.RegistrationRecord); err != nil {
		return nil, errcode.Status(h.log, "RegisterFinish/校验 RegistrationRecord", err)
	}

	e := &dbmodel.UserE2ee{
		OpaqueRecord:     req.RegistrationRecord,
		OpaqueSuite:      h.opaque.Suite(),
		KeyBundle:        req.KeyBundle.KeyBundle,
		KeyBundleNonce:   req.KeyBundle.KeyBundleNonce,
		KeyBundleVersion: int32(req.KeyBundle.KeyBundleVersion),
		RecoveryBundle:   req.KeyBundle.RecoveryBundle,
		RecoveryNonce:    req.KeyBundle.RecoveryNonce,
		RecoverySalt:     req.KeyBundle.RecoverySalt,
		RecoveryVersion:  int32(req.KeyBundle.RecoveryVersion),
		Ed25519PublicKey: req.KeyBundle.Ed25519PublicKey,
		X25519PublicKey:  req.KeyBundle.X25519PublicKey,
	}
	u, err := h.st.CreateUserWithE2EE(ctx, state.Email, state.Username, state.Xid, e)
	if err != nil {
		return nil, errcode.Status(h.log, "RegisterFinish/CreateUserWithE2EE", err)
	}
	// 待定态一次性：创建成功后删除（删除失败不阻断注册，TTL 会自然过期）
	if err := h.rdb.Del(ctx, registerStateKey(req.RegistrationId)).Err(); err != nil {
		h.log.Warn("RegisterFinish/删除待定态失败", "err", err)
	}
	return &userv1.RegisterFinishResponse{User: userToProto(u)}, nil
}
