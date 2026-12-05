// 测试用 OPAQUE 客户端：模拟浏览器完成注册 / 登录 / 改密协议
//
// 服务端测试与端到端测试共用：客户端只看 RPC 报文，不接触服务端密钥材料。
package server

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"testing"

	"github.com/bytemare/opaque"

	userv1 "github.com/gangantongxue/GanRAG/api/gen/user/v1"
)

// opaqueFlow 注册/登录/改密所需的 RPC 集合（Handler 与 gRPC 客户端适配器都实现）
type opaqueFlow interface {
	RegisterStart(context.Context, *userv1.RegisterStartRequest) (*userv1.RegisterStartResponse, error)
	RegisterFinish(context.Context, *userv1.RegisterFinishRequest) (*userv1.RegisterFinishResponse, error)
	LoginStart(context.Context, *userv1.LoginStartRequest) (*userv1.LoginStartResponse, error)
	LoginFinish(context.Context, *userv1.LoginFinishRequest) (*userv1.LoginFinishResponse, error)
	ChangePasswordStart(context.Context, *userv1.ChangePasswordStartRequest) (*userv1.ChangePasswordStartResponse, error)
	ChangePasswordFinish(context.Context, *userv1.ChangePasswordFinishRequest) (*userv1.ChangePasswordFinishResponse, error)
	ChangePasswordCommit(context.Context, *userv1.ChangePasswordCommitRequest) (*userv1.ChangePasswordCommitResponse, error)
}

// grpcFlow 把 gRPC 客户端适配为 opaqueFlow（去除 per-call 选项）
type grpcFlow struct{ c userv1.UserServiceClient }

func (g grpcFlow) RegisterStart(ctx context.Context, r *userv1.RegisterStartRequest) (*userv1.RegisterStartResponse, error) {
	return g.c.RegisterStart(ctx, r)
}
func (g grpcFlow) RegisterFinish(ctx context.Context, r *userv1.RegisterFinishRequest) (*userv1.RegisterFinishResponse, error) {
	return g.c.RegisterFinish(ctx, r)
}
func (g grpcFlow) LoginStart(ctx context.Context, r *userv1.LoginStartRequest) (*userv1.LoginStartResponse, error) {
	return g.c.LoginStart(ctx, r)
}
func (g grpcFlow) LoginFinish(ctx context.Context, r *userv1.LoginFinishRequest) (*userv1.LoginFinishResponse, error) {
	return g.c.LoginFinish(ctx, r)
}
func (g grpcFlow) ChangePasswordStart(ctx context.Context, r *userv1.ChangePasswordStartRequest) (*userv1.ChangePasswordStartResponse, error) {
	return g.c.ChangePasswordStart(ctx, r)
}
func (g grpcFlow) ChangePasswordFinish(ctx context.Context, r *userv1.ChangePasswordFinishRequest) (*userv1.ChangePasswordFinishResponse, error) {
	return g.c.ChangePasswordFinish(ctx, r)
}
func (g grpcFlow) ChangePasswordCommit(ctx context.Context, r *userv1.ChangePasswordCommitRequest) (*userv1.ChangePasswordCommitResponse, error) {
	return g.c.ChangePasswordCommit(ctx, r)
}

// opaqueTester 测试客户端（与服务端使用同一套件标识）
type opaqueTester struct {
	conf *opaque.Configuration
	des  *opaque.Deserializer
}

// newOpaqueTester 构造测试客户端（DefaultConfiguration 与服务端一致）
func newOpaqueTester(t *testing.T) *opaqueTester {
	t.Helper()
	conf := opaque.DefaultConfiguration()
	des, err := conf.Deserializer()
	if err != nil {
		t.Fatalf("初始化 OPAQUE 反序列化器失败: %v", err)
	}
	return &opaqueTester{conf: conf, des: des}
}

// testIdentity 长期身份公钥（测试用真实 Ed25519 / X25519 密钥对，私钥不入库）
type testIdentity struct {
	Ed25519PublicKey []byte
	X25519PublicKey  []byte
}

// newTestIdentity 生成一对 Ed25519 / X25519 公钥
func newTestIdentity(t *testing.T) testIdentity {
	t.Helper()
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成 Ed25519 密钥失败: %v", err)
	}
	xKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成 X25519 密钥失败: %v", err)
	}
	return testIdentity{Ed25519PublicKey: edPub, X25519PublicKey: xKey.PublicKey().Bytes()}
}

// randBytes 生成随机字节（测试用密文占位，服务端不解析内容）
func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("生成随机字节失败: %v", err)
	}
	return b
}

// newTestKeyBundle 构造结构合法的密钥材料（密文内容随机，服务端只校验长度）
func newTestKeyBundle(t *testing.T, id testIdentity) *userv1.E2EEKeyBundle {
	t.Helper()
	return &userv1.E2EEKeyBundle{
		KeyBundle:        randBytes(t, 82),
		KeyBundleNonce:   randBytes(t, 12),
		KeyBundleVersion: 1,
		RecoveryBundle:   randBytes(t, 82),
		RecoveryNonce:    randBytes(t, 12),
		RecoverySalt:     randBytes(t, 16),
		RecoveryVersion:  1,
		Ed25519PublicKey: id.Ed25519PublicKey,
		X25519PublicKey:  id.X25519PublicKey,
	}
}

// register 完成两轮注册，返回用户与密钥材料（供后续断言登录回传）
func (o *opaqueTester) register(t *testing.T, ctx context.Context, api opaqueFlow,
	email, code, username, password string) (*userv1.User, *userv1.E2EEKeyBundle) {
	t.Helper()
	client, err := o.conf.Client()
	if err != nil {
		t.Fatalf("创建 OPAQUE 客户端失败: %v", err)
	}
	defer client.ClearState()

	regReq, err := client.RegistrationInit([]byte(password))
	if err != nil {
		t.Fatalf("RegistrationInit() 错误: %v", err)
	}
	start, err := api.RegisterStart(ctx, &userv1.RegisterStartRequest{
		Email: email, Code: code, Username: username,
		RegistrationRequest: regReq.Serialize(),
	})
	if err != nil {
		t.Fatalf("RegisterStart(%s) 错误: %v", email, err)
	}
	regResp, err := o.des.RegistrationResponse(start.RegistrationResponse)
	if err != nil {
		t.Fatalf("解析 RegistrationResponse 失败: %v", err)
	}
	record, _, err := client.RegistrationFinalize(regResp,
		[]byte(start.ClientIdentity), []byte(start.ServerIdentity))
	if err != nil {
		t.Fatalf("RegistrationFinalize() 错误: %v", err)
	}

	kb := newTestKeyBundle(t, newTestIdentity(t))
	finish, err := api.RegisterFinish(ctx, &userv1.RegisterFinishRequest{
		RegistrationId:     start.RegistrationId,
		RegistrationRecord: record.Serialize(),
		KeyBundle:          kb,
	})
	if err != nil {
		t.Fatalf("RegisterFinish(%s) 错误: %v", email, err)
	}
	return finish.User, kb
}

// clientErr 标记客户端侧 OPAQUE 失败（密码错误时 GenerateKE3 本地失败，KE3 不会发往服务端）
var clientErr = fmt.Errorf("客户端 OPAQUE 校验失败")

// login 完成两轮登录；密码错误时返回 clientErr（客户端本地失败，不发送 KE3）
func (o *opaqueTester) login(api opaqueFlow, email, password, deviceID, deviceInfo string) (*userv1.LoginFinishResponse, error) {
	ctx := context.Background()
	client, err := o.conf.Client()
	if err != nil {
		return nil, err
	}
	defer client.ClearState()

	ke1, err := client.GenerateKE1([]byte(password))
	if err != nil {
		return nil, err
	}
	start, err := api.LoginStart(ctx, &userv1.LoginStartRequest{Email: email, Ke1: ke1.Serialize()})
	if err != nil {
		return nil, err
	}
	ke2, err := o.des.KE2(start.Ke2)
	if err != nil {
		return nil, err
	}
	ke3, _, _, err := client.GenerateKE3(ke2,
		[]byte(start.ClientIdentity), []byte(start.ServerIdentity))
	if err != nil {
		return nil, clientErr
	}
	return api.LoginFinish(ctx, &userv1.LoginFinishRequest{
		LoginId:    start.LoginId,
		Ke3:        ke3.Serialize(),
		DeviceId:   deviceID,
		DeviceInfo: deviceInfo,
	})
}

// mustLogin 登录成功断言（测试辅助）
func (o *opaqueTester) mustLogin(t *testing.T, api opaqueFlow, email, password string) *userv1.LoginFinishResponse {
	t.Helper()
	resp, err := o.login(api, email, password, "", "")
	if err != nil {
		t.Fatalf("Login(%s) 错误: %v", email, err)
	}
	return resp
}

// changePassword 用旧密码完成 OPAQUE 握手后以新密码重新注册并提交
//
// 返回错误来自任一步骤（旧密码错误时 GenerateKE3 本地失败，返回 clientErr）。
func (o *opaqueTester) changePassword(t *testing.T, api opaqueFlow, userXID, oldPassword, newPassword string, id testIdentity) error {
	t.Helper()
	ctx := context.Background()

	// 1) 旧密码 KE1 → KE2 → KE3
	c1, err := o.conf.Client()
	if err != nil {
		return err
	}
	defer c1.ClearState()
	ke1, err := c1.GenerateKE1([]byte(oldPassword))
	if err != nil {
		return err
	}
	start, err := api.ChangePasswordStart(ctx, &userv1.ChangePasswordStartRequest{UserXid: userXID, Ke1: ke1.Serialize()})
	if err != nil {
		return err
	}
	ke2, err := o.des.KE2(start.Ke2)
	if err != nil {
		return err
	}
	ke3, _, _, err := c1.GenerateKE3(ke2, []byte(start.ClientIdentity), []byte(start.ServerIdentity))
	if err != nil {
		return clientErr
	}

	// 2) 新密码 RegistrationRequest → RegistrationResponse
	c2, err := o.conf.Client()
	if err != nil {
		return err
	}
	defer c2.ClearState()
	regReq, err := c2.RegistrationInit([]byte(newPassword))
	if err != nil {
		return err
	}
	finish, err := api.ChangePasswordFinish(ctx, &userv1.ChangePasswordFinishRequest{
		UserXid: userXID, ChangeId: start.ChangeId,
		Ke3: ke3.Serialize(), RegistrationRequest: regReq.Serialize(),
	})
	if err != nil {
		return err
	}
	regResp, err := o.des.RegistrationResponse(finish.RegistrationResponse)
	if err != nil {
		return err
	}
	record, _, err := c2.RegistrationFinalize(regResp,
		[]byte(start.ClientIdentity), []byte(start.ServerIdentity))
	if err != nil {
		return err
	}

	// 3) 提交新 record + 用同一长期身份公钥的新 key bundle
	_, err = api.ChangePasswordCommit(ctx, &userv1.ChangePasswordCommitRequest{
		UserXid:            userXID,
		ChangeId:           start.ChangeId,
		RegistrationRecord: record.Serialize(),
		KeyBundle:          newTestKeyBundle(t, id),
	})
	return err
}

// genRegistrationRequest 生成有效 RegistrationRequest（注册第一轮用）
func genRegistrationRequest(t *testing.T, o *opaqueTester, password string) []byte {
	t.Helper()
	c, err := o.conf.Client()
	if err != nil {
		t.Fatalf("创建 OPAQUE 客户端失败: %v", err)
	}
	defer c.ClearState()
	req, err := c.RegistrationInit([]byte(password))
	if err != nil {
		t.Fatalf("RegistrationInit() 错误: %v", err)
	}
	return req.Serialize()
}
