// 修改密码：OPAQUE 三轮流程（Start → Finish → Commit）
//
// 先用旧密码完成 OPAQUE 登录握手证明持有旧凭证，再用新密码重新注册并替换
// user_e2ee 记录；recovery_* 保持不变（恢复码继续有效），完成后吊销全部会话
// （docs/e2ee.md §8）。长期身份公钥必须保持不变，防止不持有恢复码即可换身份。
package server

import (
	"bytes"
	"context"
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

// opaqueChangeTTL 改密票据有效期（覆盖 KE3 校验 + 用新密码注册两轮）
const opaqueChangeTTL = 5 * time.Minute

// 改密票据阶段
const (
	changeStageKE3      = "ke3"      // 等待旧密码 KE3
	changeStageRegister = "register" // KE3 已通过，等待新密码 RegistrationRecord
)

// changeStateKey 改密票据 Redis key
func changeStateKey(id string) string { return "user:opaque_change:" + id }

// changeState Redis 暂存的改密上下文
type changeState struct {
	UserID        int64  `json:"user_id"`
	UserXID       string `json:"user_xid"`
	Stage         string `json:"stage"`
	ClientMAC     []byte `json:"client_mac"`
	SessionSecret []byte `json:"session_secret"`
}

// ChangePasswordStart 改密第一轮：用旧密码生成 KE1，返回 KE2 与改密票据
//
// 错误码：InvalidArgument 参数/报文不合法；Unauthenticated 用户失效或协议失败。
func (h *Handler) ChangePasswordStart(ctx context.Context, req *userv1.ChangePasswordStartRequest) (*userv1.ChangePasswordStartResponse, error) {
	if !eid.Match(req.UserXid, eid.User) {
		return nil, errcode.InvalidArgument("用户标识不合法")
	}
	if n := len(req.Ke1); n == 0 || n > maxOpaqueKE1Len {
		return nil, errOpaqueMessage
	}

	u, err := h.st.GetUserByXID(ctx, req.UserXid)
	if err != nil {
		if errors.Is(err, store.ErrUserNotFound) {
			return nil, errAuthFailed
		}
		return nil, errcode.Status(h.log, "ChangePasswordStart/查询用户", err)
	}
	e, err := h.st.GetE2EEByUserID(ctx, u.ID)
	if err != nil {
		h.log.Error("ChangePasswordStart/用户缺少认证材料", "user_xid", u.Xid, "err", err)
		return nil, errAuthFailed
	}
	if e.OpaqueSuite != h.opaque.Suite() {
		h.log.Error("ChangePasswordStart/套件不一致", "user_xid", u.Xid, "suite", e.OpaqueSuite)
		return nil, errAuthFailed
	}

	ke2, clientMAC, sessionSecret, err := h.opaque.LoginStart(req.Ke1, e.OpaqueRecord, u.Xid)
	if err != nil {
		if errors.Is(err, auth.ErrOpaqueMessage) {
			return nil, errcode.Status(h.log, "ChangePasswordStart/GenerateKE2", err)
		}
		h.log.Warn("ChangePasswordStart/协议失败", "user_xid", u.Xid, "err", err)
		return nil, errAuthFailed
	}

	changeID, err := newStateID()
	if err != nil {
		return nil, errcode.Status(h.log, "ChangePasswordStart/生成票据", err)
	}
	raw, err := json.Marshal(changeState{
		UserID: u.ID, UserXID: u.Xid, Stage: changeStageKE3,
		ClientMAC: clientMAC, SessionSecret: sessionSecret,
	})
	if err != nil {
		return nil, errcode.Status(h.log, "ChangePasswordStart/序列化票据", err)
	}
	if err := h.rdb.Set(ctx, changeStateKey(changeID), raw, opaqueChangeTTL).Err(); err != nil {
		return nil, errcode.Status(h.log, "ChangePasswordStart/写入票据", err)
	}

	return &userv1.ChangePasswordStartResponse{
		ChangeId:       changeID,
		Ke2:            ke2,
		ClientIdentity: u.Xid,
		ServerIdentity: string(h.opaque.ServerIdentity()),
		OpaqueSuite:    h.opaque.Suite(),
	}, nil
}

// ChangePasswordFinish 改密第二轮：校验旧密码 KE3，并处理新密码的 RegistrationRequest
//
// 错误码：InvalidArgument 参数/报文不合法；Unauthenticated 票据失效或旧密码错误。
func (h *Handler) ChangePasswordFinish(ctx context.Context, req *userv1.ChangePasswordFinishRequest) (*userv1.ChangePasswordFinishResponse, error) {
	state, err := h.loadChangeState(ctx, req.UserXid, req.ChangeId)
	if err != nil {
		return nil, err
	}
	if state.Stage != changeStageKE3 {
		return nil, errChangeTicketInvalid
	}
	if n := len(req.Ke3); n == 0 || n > maxOpaqueKE3Len {
		return nil, errOpaqueMessage
	}
	if n := len(req.RegistrationRequest); n == 0 || n > maxOpaqueRegistrationLen {
		return nil, errOpaqueMessage
	}

	if err := h.opaque.LoginFinish(req.Ke3, state.ClientMAC); err != nil {
		h.deleteChangeState(ctx, req.ChangeId)
		if errors.Is(err, auth.ErrOpaqueMessage) {
			return nil, errcode.Status(h.log, "ChangePasswordFinish/KE3 报文", err)
		}
		h.log.Warn("ChangePasswordFinish/旧密码校验失败", "user_xid", req.UserXid)
		return nil, errOldPasswordWrong
	}

	regResp, err := h.opaque.RegistrationResponse(req.RegistrationRequest, state.UserXID)
	if err != nil {
		h.deleteChangeState(ctx, req.ChangeId)
		return nil, errcode.Status(h.log, "ChangePasswordFinish/RegistrationResponse", err)
	}

	// 进入注册阶段：清空 KE3 短态，仅保留用户标识（一次性票据继续复用同一 ID）
	state.Stage = changeStageRegister
	state.ClientMAC = nil
	state.SessionSecret = nil
	if err := h.saveChangeState(ctx, req.ChangeId, state); err != nil {
		return nil, err
	}
	return &userv1.ChangePasswordFinishResponse{RegistrationResponse: regResp}, nil
}

// ChangePasswordCommit 改密第三轮：提交新 RegistrationRecord 与 key bundle 密文
//
// 事务内替换 user_e2ee（recovery_* 不变）并吊销全部会话。
// 错误码：InvalidArgument 报文/密钥材料不合法；Unauthenticated 票据失效。
func (h *Handler) ChangePasswordCommit(ctx context.Context, req *userv1.ChangePasswordCommitRequest) (*userv1.ChangePasswordCommitResponse, error) {
	if err := validateKeyBundle(req.KeyBundle, false); err != nil {
		return nil, err
	}
	if n := len(req.RegistrationRecord); n == 0 || n > maxOpaqueRecordLen {
		return nil, errOpaqueMessage
	}
	state, err := h.loadChangeState(ctx, req.UserXid, req.ChangeId)
	if err != nil {
		return nil, err
	}
	if state.Stage != changeStageRegister {
		return nil, errChangeTicketInvalid
	}
	if err := h.opaque.ValidateRegistrationRecord(req.RegistrationRecord); err != nil {
		return nil, errcode.Status(h.log, "ChangePasswordCommit/校验 RegistrationRecord", err)
	}

	// 长期身份公钥不允许更换：改密只更换 key bundle 的保护密钥（docs/e2ee.md §8）
	old, err := h.st.GetE2EEByUserID(ctx, state.UserID)
	if err != nil {
		return nil, errcode.Status(h.log, "ChangePasswordCommit/查询认证材料", err)
	}
	if !bytes.Equal(old.Ed25519PublicKey, req.KeyBundle.Ed25519PublicKey) ||
		!bytes.Equal(old.X25519PublicKey, req.KeyBundle.X25519PublicKey) {
		h.log.Warn("ChangePasswordCommit/身份公钥不一致", "user_xid", req.UserXid)
		return nil, errKeyMaterialInvalid
	}

	err = h.st.ReplaceE2EE(ctx, state.UserID, &store.E2EEKeyBundleUpdate{
		RegistrationRecord: req.RegistrationRecord,
		OpaqueSuite:        h.opaque.Suite(),
		KeyBundle:          req.KeyBundle.KeyBundle,
		KeyBundleNonce:     req.KeyBundle.KeyBundleNonce,
		KeyBundleVersion:   int32(req.KeyBundle.KeyBundleVersion),
		Ed25519PublicKey:   req.KeyBundle.Ed25519PublicKey,
		X25519PublicKey:    req.KeyBundle.X25519PublicKey,
	})
	if err != nil {
		return nil, errcode.Status(h.log, "ChangePasswordCommit/ReplaceE2EE", err)
	}
	h.deleteChangeState(ctx, req.ChangeId)
	return &userv1.ChangePasswordCommitResponse{}, nil
}

// loadChangeState 读取并校验改密票据与用户绑定关系
func (h *Handler) loadChangeState(ctx context.Context, userXID, changeID string) (*changeState, error) {
	if !eid.Match(userXID, eid.User) {
		return nil, errcode.InvalidArgument("用户标识不合法")
	}
	if changeID == "" {
		return nil, errcode.InvalidArgument("改密票据不能为空")
	}
	raw, err := h.rdb.Get(ctx, changeStateKey(changeID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, errChangeTicketInvalid
	}
	if err != nil {
		return nil, errcode.Status(h.log, "读取改密票据", err)
	}
	var state changeState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, errcode.Status(h.log, "解析改密票据", err)
	}
	// 票据必须绑定当前登录用户，防跨账号使用
	if state.UserXID != userXID {
		return nil, errChangeTicketInvalid
	}
	return &state, nil
}

// saveChangeState 覆写改密票据（保留剩余有效期则重置为完整 TTL）
func (h *Handler) saveChangeState(ctx context.Context, changeID string, state *changeState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return errcode.Status(h.log, "序列化改密票据", err)
	}
	if err := h.rdb.Set(ctx, changeStateKey(changeID), raw, opaqueChangeTTL).Err(); err != nil {
		return errcode.Status(h.log, "写入改密票据", err)
	}
	return nil
}

// deleteChangeState 删除改密票据（失败只记日志，TTL 会自然过期）
func (h *Handler) deleteChangeState(ctx context.Context, changeID string) {
	if err := h.rdb.Del(context.WithoutCancel(ctx), changeStateKey(changeID)).Err(); err != nil {
		h.log.Warn("删除改密票据失败", "err", err)
	}
}
