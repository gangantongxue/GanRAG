// Package handler 提供下游 gRPC 服务的 HTTP 转发实现
//
// 每个转发 handler 做三件事：绑定并校验请求体 → 调用 gRPC 客户端 →
// 成功用 protojson 直出响应，失败映射为统一错误体。
// 认证采用 OPAQUE 多轮流程，HTTP 层只透传协议报文（JSON 中为 base64 字符串），
// 不了解协议细节，也不接触密码明文（docs/e2ee.md）。
package handler

import (
	"context"
	"log/slog"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	userv1 "github.com/gangantongxue/GanRAG/api/gen/user/v1"
	"github.com/gangantongxue/GanRAG/pkg/errcode"
	"github.com/gangantongxue/GanRAG/service/gateway/pkg/auth"
)

// UserHandler user 服务 gRPC 接口的 HTTP 转发 handler
type UserHandler struct {
	client userv1.UserServiceClient // user 服务客户端
	log    *slog.Logger             // 日志（错误细节只写日志，不回传内部信息）
}

// NewUserHandler 创建 user 转发 handler
//
// 参数：
//   - conn: 到 user 服务的 gRPC 连接
//   - log: 日志实例
//
// 返回：
//   - *UserHandler: handler 实例
func NewUserHandler(conn *grpc.ClientConn, log *slog.Logger) *UserHandler {
	return &UserHandler{client: userv1.NewUserServiceClient(conn), log: log}
}

// registerStartRequest POST /api/v1/auth/register/start 请求体
type registerStartRequest struct {
	Email               string `json:"email"`                // 邮箱（唯一登录标识）
	Code                string `json:"code"`                 // 邮箱验证码（scene=register）
	Username            string `json:"username"`             // 展示名，可选（≤64 字符）
	RegistrationRequest []byte `json:"registration_request"` // OPAQUE RegistrationRequest（base64）
}

// e2eeKeyBundle 客户端加密后的长期密钥包与恢复包（服务器只存不解析）
type e2eeKeyBundle struct {
	KeyBundle        []byte `json:"key_bundle"`
	KeyBundleNonce   []byte `json:"key_bundle_nonce"`
	KeyBundleVersion uint32 `json:"key_bundle_version"`
	RecoveryBundle   []byte `json:"recovery_bundle"`
	RecoveryNonce    []byte `json:"recovery_nonce"`
	RecoverySalt     []byte `json:"recovery_salt"`
	RecoveryVersion  uint32 `json:"recovery_version"`
	Ed25519PublicKey []byte `json:"ed25519_public_key"`
	X25519PublicKey  []byte `json:"x25519_public_key"`
}

// registerFinishRequest POST /api/v1/auth/register/finish 请求体
type registerFinishRequest struct {
	RegistrationID     string         `json:"registration_id"`
	RegistrationRecord []byte         `json:"registration_record"` // OPAQUE RegistrationRecord（base64）
	KeyBundle          *e2eeKeyBundle `json:"key_bundle"`
}

// loginStartRequest POST /api/v1/auth/login/start 请求体
type loginStartRequest struct {
	Email string `json:"email"`
	Ke1   []byte `json:"ke1"` // OPAQUE KE1（base64）
}

// loginFinishRequest POST /api/v1/auth/login/finish 请求体
type loginFinishRequest struct {
	LoginID    string `json:"login_id"`
	Ke3        []byte `json:"ke3"`         // OPAQUE KE3（base64）
	DeviceID   string `json:"device_id"`   // 设备码（可选；前端 localStorage 回填）
	DeviceInfo string `json:"device_info"` // 设备信息（可选；缺省取 User-Agent）
}

// changePasswordStartRequest POST /api/v1/users/me/password/start 请求体
type changePasswordStartRequest struct {
	Ke1 []byte `json:"ke1"` // 旧密码生成的 OPAQUE KE1（base64）
}

// changePasswordFinishRequest POST /api/v1/users/me/password/finish 请求体
type changePasswordFinishRequest struct {
	ChangeID            string `json:"change_id"`
	Ke3                 []byte `json:"ke3"`
	RegistrationRequest []byte `json:"registration_request"` // 新密码的 OPAQUE RegistrationRequest
}

// changePasswordCommitRequest POST /api/v1/users/me/password/commit 请求体
type changePasswordCommitRequest struct {
	ChangeID           string         `json:"change_id"`
	RegistrationRecord []byte         `json:"registration_record"`
	KeyBundle          *e2eeKeyBundle `json:"key_bundle"`
}

// refreshRequest POST /api/v1/auth/refresh 请求体
type refreshRequest struct {
	RefreshToken string `json:"refresh_token"` // 不透明 refresh 令牌
}

// sendEmailCodeRequest POST /api/v1/auth/email-code 请求体
type sendEmailCodeRequest struct {
	Email string `json:"email"`
	Scene string `json:"scene"` // register | reset_password
}

// SendEmailCode 发送邮箱验证码（公开路由，防枚举：正常路径空对象响应）
func (h *UserHandler) SendEmailCode(ctx context.Context, c *app.RequestContext) {
	var req sendEmailCodeRequest
	if err := c.Bind(&req); err != nil {
		writeError(c, 400, "请求体不合法")
		return
	}
	resp, err := h.client.SendEmailCode(ctx, &userv1.SendEmailCodeRequest{
		Email: req.Email,
		Scene: req.Scene,
	})
	h.respond(c, resp, err, "send_email_code")
}

// RegisterStart 注册第一轮（公开路由）
func (h *UserHandler) RegisterStart(ctx context.Context, c *app.RequestContext) {
	var req registerStartRequest
	if err := c.Bind(&req); err != nil {
		writeError(c, 400, "请求体不合法")
		return
	}
	resp, err := h.client.RegisterStart(ctx, &userv1.RegisterStartRequest{
		Email:               req.Email,
		Code:                req.Code,
		Username:            req.Username,
		RegistrationRequest: req.RegistrationRequest,
	})
	h.respond(c, resp, err, "register_start")
}

// RegisterFinish 注册第二轮（公开路由）
func (h *UserHandler) RegisterFinish(ctx context.Context, c *app.RequestContext) {
	var req registerFinishRequest
	if err := c.Bind(&req); err != nil {
		writeError(c, 400, "请求体不合法")
		return
	}
	resp, err := h.client.RegisterFinish(ctx, &userv1.RegisterFinishRequest{
		RegistrationId:     req.RegistrationID,
		RegistrationRecord: req.RegistrationRecord,
		KeyBundle:          toProtoKeyBundle(req.KeyBundle),
	})
	h.respond(c, resp, err, "register_finish")
}

// LoginStart 登录第一轮（公开路由）
func (h *UserHandler) LoginStart(ctx context.Context, c *app.RequestContext) {
	var req loginStartRequest
	if err := c.Bind(&req); err != nil {
		writeError(c, 400, "请求体不合法")
		return
	}
	resp, err := h.client.LoginStart(ctx, &userv1.LoginStartRequest{
		Email: req.Email,
		Ke1:   req.Ke1,
	})
	h.respond(c, resp, err, "login_start")
}

// LoginFinish 登录第二轮（公开路由）
//
// 设备 ID 取值优先级（data-model.md「设备标识（device_id）口径」）：
// 请求体（前端 localStorage）> did cookie > 留空由 user 服务生成；
// 登录成功后 Set-Cookie did=（HttpOnly + SameSite=Lax，每次登录续期 1 年）。
func (h *UserHandler) LoginFinish(ctx context.Context, c *app.RequestContext) {
	var req loginFinishRequest
	if err := c.Bind(&req); err != nil {
		writeError(c, 400, "请求体不合法")
		return
	}
	deviceID := req.DeviceID
	if deviceID == "" {
		// 请求体缺失时读 did cookie 填入（不校验格式，由 user 服务权威核对）
		deviceID = string(c.Cookie("did"))
	}
	deviceInfo := req.DeviceInfo
	if deviceInfo == "" {
		// 缺省取 User-Agent 截断 255 字符（仅设备列表展示用）
		deviceInfo = truncateDeviceInfo(string(c.Request.Header.UserAgent()))
	}
	resp, err := h.client.LoginFinish(ctx, &userv1.LoginFinishRequest{
		LoginId:    req.LoginID,
		Ke3:        req.Ke3,
		DeviceId:   deviceID,
		DeviceInfo: deviceInfo,
	})
	if err == nil && resp.GetDeviceId() != "" {
		// cookie 收敛为本次生效的设备码（与请求体不一致时以响应为准）
		h.setDidCookie(c, resp.GetDeviceId())
	}
	h.respond(c, resp, err, "login_finish")
}

// ChangePasswordStart 改密第一轮（需验签）
//
// 用户 xid 由验签结果注入请求，不信任请求体。
func (h *UserHandler) ChangePasswordStart(ctx context.Context, c *app.RequestContext) {
	var req changePasswordStartRequest
	if err := c.Bind(&req); err != nil {
		writeError(c, 400, "请求体不合法")
		return
	}
	resp, err := h.client.ChangePasswordStart(ctx, &userv1.ChangePasswordStartRequest{
		UserXid: auth.UserXID(c),
		Ke1:     req.Ke1,
	})
	h.respond(c, resp, err, "change_password_start")
}

// ChangePasswordFinish 改密第二轮（需验签）
func (h *UserHandler) ChangePasswordFinish(ctx context.Context, c *app.RequestContext) {
	var req changePasswordFinishRequest
	if err := c.Bind(&req); err != nil {
		writeError(c, 400, "请求体不合法")
		return
	}
	resp, err := h.client.ChangePasswordFinish(ctx, &userv1.ChangePasswordFinishRequest{
		UserXid:             auth.UserXID(c),
		ChangeId:            req.ChangeID,
		Ke3:                 req.Ke3,
		RegistrationRequest: req.RegistrationRequest,
	})
	h.respond(c, resp, err, "change_password_finish")
}

// ChangePasswordCommit 改密第三轮（需验签）
func (h *UserHandler) ChangePasswordCommit(ctx context.Context, c *app.RequestContext) {
	var req changePasswordCommitRequest
	if err := c.Bind(&req); err != nil {
		writeError(c, 400, "请求体不合法")
		return
	}
	resp, err := h.client.ChangePasswordCommit(ctx, &userv1.ChangePasswordCommitRequest{
		UserXid:            auth.UserXID(c),
		ChangeId:           req.ChangeID,
		RegistrationRecord: req.RegistrationRecord,
		KeyBundle:          toProtoKeyBundle(req.KeyBundle),
	})
	h.respond(c, resp, err, "change_password_commit")
}

// toProtoKeyBundle HTTP 请求体 → proto 密钥材料（nil 安全）
func toProtoKeyBundle(k *e2eeKeyBundle) *userv1.E2EEKeyBundle {
	if k == nil {
		return nil
	}
	return &userv1.E2EEKeyBundle{
		KeyBundle:        k.KeyBundle,
		KeyBundleNonce:   k.KeyBundleNonce,
		KeyBundleVersion: k.KeyBundleVersion,
		RecoveryBundle:   k.RecoveryBundle,
		RecoveryNonce:    k.RecoveryNonce,
		RecoverySalt:     k.RecoverySalt,
		RecoveryVersion:  k.RecoveryVersion,
		Ed25519PublicKey: k.Ed25519PublicKey,
		X25519PublicKey:  k.X25519PublicKey,
	}
}

// Refresh 刷新令牌对（公开路由，按设计必须绕过 access 校验）
func (h *UserHandler) Refresh(ctx context.Context, c *app.RequestContext) {
	var req refreshRequest
	if err := c.Bind(&req); err != nil {
		writeError(c, 400, "请求体不合法")
		return
	}
	resp, err := h.client.Refresh(ctx, &userv1.RefreshRequest{
		RefreshToken: req.RefreshToken,
	})
	h.respond(c, resp, err, "refresh")
}

// Me 获取当前登录用户信息（需验签）
//
// 用户 xid 取自验签通过的 access token，不接受请求体/查询参数指定。
func (h *UserHandler) Me(ctx context.Context, c *app.RequestContext) {
	resp, err := h.client.GetUser(ctx, &userv1.GetUserRequest{
		Xid: auth.UserXID(c),
	})
	h.respond(c, resp, err, "get_user")
}

// maxDeviceInfoLen 设备信息最大长度（对应 sessions.device_info VARCHAR(255)）
const maxDeviceInfoLen = 255

// truncateDeviceInfo 设备信息截断到 255 字符（按字符数，与 VARCHAR(255) 口径一致）
func truncateDeviceInfo(s string) string {
	r := []rune(s)
	if len(r) > maxDeviceInfoLen {
		return string(r[:maxDeviceInfoLen])
	}
	return s
}

// setDidCookie 设备码 cookie：HttpOnly + SameSite=Lax，Max-Age 1 年每次登录续期；
// Secure 随请求是否 HTTPS 动态置位（生产 https 自动带，本地 http 开发不受影响）
func (h *UserHandler) setDidCookie(c *app.RequestContext, deviceID string) {
	https := string(c.Request.URI().Scheme()) == "https" ||
		c.Request.Header.Get("X-Forwarded-Proto") == "https"
	c.SetCookie("did", deviceID, 31536000, "/", "",
		protocol.CookieSameSiteLaxMode, https, true)
}

// respond 统一处理 gRPC 调用结果：成功 protojson 直出，失败映射统一错误体
//
// 参数：
//   - c: Hertz 请求上下文
//   - resp: gRPC 响应（proto 消息）
//   - err: gRPC 调用错误
//   - op: 操作名，用于日志定位
func (h *UserHandler) respond(c *app.RequestContext, resp proto.Message, err error, op string) {
	if err != nil {
		h.writeRPCError(c, err, op)
		return
	}
	writeProto(c, resp)
}

// writeProto 将 gRPC 响应用 protojson 序列化后包进统一信封 {"code": 200, "message": "ok", "data": ...}
//
// data 内字段名遵循 proto 的 JSON 名称（camelCase），前端字段与 proto 定义一一对应，
// 无需在网关层维护重复的响应结构体。
//
// 参数：
//   - c: Hertz 请求上下文
//   - m: gRPC 响应消息
func writeProto(c *app.RequestContext, m proto.Message) {
	b, err := protojson.Marshal(m)
	if err != nil {
		// protojson 序列化失败属程序性错误，不回传细节
		writeError(c, 500, "内部错误")
		return
	}
	c.SetStatusCode(200)
	c.SetContentType("application/json")
	// protojson 结果是合法 JSON 值，直接嵌入信封 data 槽位（空消息为 {}）
	c.SetBodyString(`{"code":200,"message":"ok","data":` + string(b) + `}`)
}

// writeError 写统一信封错误体 {"code": <兜底业务码>, "message": <可展示信息>, "data": null}
// 并中断后续处理（兜底业务码 = HTTP 状态码 × 100）
//
// 参数：
//   - c: Hertz 请求上下文
//   - code: HTTP 状态码（同时推导兜底业务码 code×100）
//   - message: 可直接展示给用户的错误信息
func writeError(c *app.RequestContext, code int, message string) {
	writeErrorBiz(c, code, code*100, message)
}

// writeErrorBiz 写带具体业务码的统一信封错误体（业务错误经 errcode.BizCode 提取）
//
// 参数：
//   - c: Hertz 请求上下文
//   - code: HTTP 状态码（传输语义）
//   - biz: 业务错误码（前端判别用，5 位 HHNNN）
//   - message: 可直接展示给用户的错误信息
func writeErrorBiz(c *app.RequestContext, code, biz int, message string) {
	c.AbortWithStatusJSON(code, map[string]any{"code": biz, "message": message, "data": nil})
}

// writeRPCError 将 gRPC 状态码映射为 HTTP 状态码与统一信封错误体，错误细节只写日志
//
// 参数：
//   - c: Hertz 请求上下文
//   - err: gRPC 调用错误
//   - op: 操作名，用于日志定位
func (h *UserHandler) writeRPCError(c *app.RequestContext, err error, op string) {
	st, ok := status.FromError(err)
	if !ok {
		// 非 gRPC 状态错误（如连接失败）：不回传细节，归为 502
		h.log.Error("转发失败", "op", op, "err", err)
		writeError(c, 502, "下游服务不可用")
		return
	}
	switch st.Code() {
	case codes.Internal:
		// 内部错误细节只写日志，不回传
		h.log.Error("下游内部错误", "op", op, "err", st.Message())
		writeError(c, 500, "内部错误")
	case codes.Unavailable, codes.DeadlineExceeded:
		// 连接失败/超时：gRPC 错误串含地址等细节，只回通用信息
		h.log.Error("下游不可用", "op", op, "err", st.Message())
		writeError(c, 502, "下游服务不可用")
	default:
		// 业务错误（参数不合法、未认证、冲突等）：message 由 user 服务设计为可直接展示，
		// 业务码从 gRPC status details 提取（取不到按 gRPC 码兜底）
		writeErrorBiz(c, errcode.HTTPStatus(st.Code()), errcode.BizCode(err), st.Message())
	}
}
