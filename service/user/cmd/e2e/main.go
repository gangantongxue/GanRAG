// e2e 真实环境 OPAQUE 认证冒烟客户端
//
// 供 scripts/e2e.sh 调用：走真实 TCP + MySQL，完成注册 / 登录 / 刷新 / 改密全链路。
// 邮箱验证码由脚本先通过 SendEmailCode 触发并从服务日志（dev 降级通道）提取后传入。
package main

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/bytemare/opaque"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	userv1 "github.com/gangantongxue/GanRAG/api/gen/user/v1"
)

var (
	addr        = flag.String("addr", "127.0.0.1:50051", "user 服务 gRPC 地址")
	email       = flag.String("email", "", "测试邮箱（必填）")
	code        = flag.String("code", "", "注册邮箱验证码（必填）")
	password    = flag.String("password", "password123", "初始密码")
	newPassword = flag.String("new-password", "new-pass-456", "改密后的新密码")
)

func main() {
	flag.Parse()
	if *email == "" || *code == "" {
		fatalf("必须提供 -email 与 -code")
	}

	conn, err := grpc.NewClient(*addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		fatalf("连接 %s 失败: %v", *addr, err)
	}
	defer conn.Close()
	c := userv1.NewUserServiceClient(conn)

	conf := opaque.DefaultConfiguration()
	des, err := conf.Deserializer()
	if err != nil {
		fatalf("初始化 OPAQUE 反序列化器失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1) 注册两轮
	client, _ := conf.Client()
	regReq, err := client.RegistrationInit([]byte(*password))
	must(err, "RegistrationInit")
	start, err := c.RegisterStart(ctx, &userv1.RegisterStartRequest{
		Email: *email, Code: *code, RegistrationRequest: regReq.Serialize(),
	})
	must(err, "RegisterStart")
	regResp, err := des.RegistrationResponse(start.RegistrationResponse)
	must(err, "解析 RegistrationResponse")
	record, _, err := client.RegistrationFinalize(regResp,
		[]byte(start.ClientIdentity), []byte(start.ServerIdentity))
	must(err, "RegistrationFinalize")
	client.ClearState()

	id := newIdentity()
	_, err = c.RegisterFinish(ctx, &userv1.RegisterFinishRequest{
		RegistrationId:     start.RegistrationId,
		RegistrationRecord: record.Serialize(),
		KeyBundle:          newKeyBundle(id),
	})
	must(err, "RegisterFinish")
	pass("注册两轮成功")

	// 2) 登录两轮
	login := mustLogin(ctx, c, conf, des, *email, *password)
	pass("登录两轮成功（双 token）")

	// 3) 查询当前用户
	got, err := c.GetUser(ctx, &userv1.GetUserRequest{Xid: login.User.Xid})
	must(err, "GetUser")
	if got.User.Email != *email {
		fatalf("GetUser 返回邮箱不符: %s", got.User.Email)
	}
	pass("GetUser 成功")

	// 4) refresh 轮换
	r1, err := c.Refresh(ctx, &userv1.RefreshRequest{RefreshToken: login.RefreshToken})
	must(err, "Refresh")
	if r1.RefreshToken == login.RefreshToken {
		fatalf("refresh 未轮换")
	}
	pass("refresh 轮换成功")

	// 5) 改密三轮（必须沿用注册时的长期身份公钥）
	must(changePassword(ctx, c, conf, des, login.User.Xid, *password, *newPassword, id), "ChangePassword")
	pass("改密三轮成功")

	// 6) 旧密码失效（客户端本地失败）、新密码可登录
	c2, _ := conf.Client()
	ke1, _ := c2.GenerateKE1([]byte(*password))
	c2.ClearState()
	start2, err := c.LoginStart(ctx, &userv1.LoginStartRequest{Email: *email, Ke1: ke1.Serialize()})
	if err != nil {
		fatalf("LoginStart(旧密码) 失败: %v", err)
	}
	ke2, err := des.KE2(start2.Ke2)
	must(err, "解析 KE2")
	c3, _ := conf.Client()
	_, _, _, err = c3.GenerateKE3(ke2, []byte(start2.ClientIdentity), []byte(start2.ServerIdentity))
	c3.ClearState()
	if err == nil {
		fatalf("旧密码不应能完成 KE3")
	}
	pass("旧密码已失效（客户端拒绝生成 KE3）")

	mustLogin(ctx, c, conf, des, *email, *newPassword)
	pass("新密码登录成功")

	fmt.Printf("全部通过：email=%s user=%s\n", *email, login.User.Xid)
}

// identity 长期身份密钥对（注册与改密必须一致）
type identity struct {
	edPriv, edPub []byte
	xPriv         *ecdh.PrivateKey
}

func newIdentity() identity {
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	must(err, "生成 Ed25519 密钥")
	xPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	must(err, "生成 X25519 密钥")
	return identity{edPriv: edPriv, edPub: edPub, xPriv: xPriv}
}

// newKeyBundle 构造结构合法的密钥材料（密文占位；真实客户端应生成加密后的私钥包）
func newKeyBundle(id identity) *userv1.E2EEKeyBundle {
	rb := func(n int) []byte {
		b := make([]byte, n)
		if _, err := rand.Read(b); err != nil {
			fatalf("生成随机字节失败: %v", err)
		}
		return b
	}
	return &userv1.E2EEKeyBundle{
		KeyBundle:        rb(82),
		KeyBundleNonce:   rb(12),
		KeyBundleVersion: 1,
		RecoveryBundle:   rb(82),
		RecoveryNonce:    rb(12),
		RecoverySalt:     rb(16),
		RecoveryVersion:  1,
		Ed25519PublicKey: id.edPub,
		X25519PublicKey:  id.xPriv.PublicKey().Bytes(),
	}
}

// mustLogin 完成两轮登录并返回响应
func mustLogin(ctx context.Context, c userv1.UserServiceClient, conf *opaque.Configuration,
	des *opaque.Deserializer, email, password string) *userv1.LoginFinishResponse {
	client, _ := conf.Client()
	ke1, err := client.GenerateKE1([]byte(password))
	must(err, "GenerateKE1")
	start, err := c.LoginStart(ctx, &userv1.LoginStartRequest{Email: email, Ke1: ke1.Serialize()})
	must(err, "LoginStart")
	ke2, err := des.KE2(start.Ke2)
	must(err, "解析 KE2")
	ke3, _, _, err := client.GenerateKE3(ke2,
		[]byte(start.ClientIdentity), []byte(start.ServerIdentity))
	must(err, "GenerateKE3")
	client.ClearState()
	resp, err := c.LoginFinish(ctx, &userv1.LoginFinishRequest{LoginId: start.LoginId, Ke3: ke3.Serialize()})
	must(err, "LoginFinish")
	return resp
}

// changePassword 完成改密三轮
func changePassword(ctx context.Context, c userv1.UserServiceClient, conf *opaque.Configuration,
	des *opaque.Deserializer, userXID, oldPassword, newPassword string, id identity) error {
	client, _ := conf.Client()
	ke1, err := client.GenerateKE1([]byte(oldPassword))
	if err != nil {
		return err
	}
	start, err := c.ChangePasswordStart(ctx, &userv1.ChangePasswordStartRequest{UserXid: userXID, Ke1: ke1.Serialize()})
	if err != nil {
		return err
	}
	ke2, err := des.KE2(start.Ke2)
	if err != nil {
		return err
	}
	ke3, _, _, err := client.GenerateKE3(ke2, []byte(start.ClientIdentity), []byte(start.ServerIdentity))
	client.ClearState()
	if err != nil {
		return fmt.Errorf("旧密码 KE3 失败: %w", err)
	}

	client2, _ := conf.Client()
	regReq, err := client2.RegistrationInit([]byte(newPassword))
	if err != nil {
		return err
	}
	finish, err := c.ChangePasswordFinish(ctx, &userv1.ChangePasswordFinishRequest{
		UserXid: userXID, ChangeId: start.ChangeId,
		Ke3: ke3.Serialize(), RegistrationRequest: regReq.Serialize(),
	})
	if err != nil {
		return err
	}
	regResp, err := des.RegistrationResponse(finish.RegistrationResponse)
	if err != nil {
		return err
	}
	record, _, err := client2.RegistrationFinalize(regResp,
		[]byte(start.ClientIdentity), []byte(start.ServerIdentity))
	client2.ClearState()
	if err != nil {
		return err
	}
	_, err = c.ChangePasswordCommit(ctx, &userv1.ChangePasswordCommitRequest{
		UserXid: userXID, ChangeId: start.ChangeId,
		RegistrationRecord: record.Serialize(), KeyBundle: newKeyBundle(id),
	})
	return err
}

func must(err error, what string) {
	if err != nil {
		fatalf("%s 失败: %v", what, err)
	}
}

func pass(msg string) { fmt.Printf("  ✔ %s\n", msg) }

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "✘ "+format+"\n", args...)
	os.Exit(1)
}
