// OPAQUE（RFC 9807）服务端封装
//
// 只承载协议原语：注册响应、登录 KE2/KE3 校验与伪记录生成；
// Redis 状态、数据库读写、token 签发由 server 层编排。
// 套件与客户端必须一致（见 docs/e2ee.md §11.1）：
// Ristretto255-SHA512 + HKDF/HMAC/SHA-512 + Argon2id。
package auth

import (
	"encoding/base64"
	"fmt"

	"github.com/bytemare/opaque"
	"google.golang.org/grpc/codes"

	"github.com/gangantongxue/GanRAG/pkg/errcode"
)

// OPAQUE 报文相关哨兵错误（错误自带 gRPC 状态码，handler 统一走 errcode.Status）
var (
	// ErrOpaqueMessage 客户端上传的 OPAQUE 报文不合法（长度/编码/曲线点校验失败）
	ErrOpaqueMessage = errcode.New(errcode.CodeUserOpaqueMessageInvalid, codes.InvalidArgument, "认证报文不合法")
	// ErrOpaqueAuth OPAQUE 认证失败（KE3 校验不通过、伪造的登录短态等），防枚举不细分
	ErrOpaqueAuth = errcode.New(errcode.CodeUserInvalidCredentials, codes.Unauthenticated, "邮箱或密码错误")
)

// OpaqueOptions OPAQUE 服务端初始化参数
type OpaqueOptions struct {
	KeyMaterial    string // base64(opaque.ServerKeyMaterial.Encode())，必填
	ServerIdentity string // 服务端身份（参与 AKE transcript），必须与密钥材料内身份一致
	Suite          string // 套件标识，注册与登录必须一致
}

// Opaque OPAQUE 服务端封装（并发安全：库内 Server 可多协程复用）
type Opaque struct {
	conf     *opaque.Configuration
	srv      *opaque.Server
	des      *opaque.Deserializer
	identity []byte
	suite    string
}

// NewOpaque 从配置解码密钥材料并初始化 OPAQUE 服务端
//
// 返回：
//   - *Opaque: 协议封装实例
//   - error: 密钥材料缺失/编码错误/身份不一致时返回错误（启动阶段直接拒绝服务）
func NewOpaque(opt OpaqueOptions) (*Opaque, error) {
	conf := opaque.DefaultConfiguration()

	raw, err := base64.StdEncoding.DecodeString(opt.KeyMaterial)
	if err != nil {
		return nil, fmt.Errorf("opaque.key_material 不是合法 base64: %w", err)
	}
	skm, err := conf.DecodeServerKeyMaterial(raw)
	if err != nil {
		return nil, fmt.Errorf("opaque.key_material 解码失败: %w", err)
	}
	// 身份必须与密钥材料内一致：身份参与 AKE transcript，漂移会导致全部登录失败。
	if string(skm.Identity) != opt.ServerIdentity {
		return nil, fmt.Errorf("opaque.server_identity 与密钥材料内身份不一致（配置 %q，材料 %q）",
			opt.ServerIdentity, string(skm.Identity))
	}

	srv, err := conf.Server()
	if err != nil {
		return nil, fmt.Errorf("初始化 OPAQUE 服务端失败: %w", err)
	}
	if err := srv.SetKeyMaterial(skm); err != nil {
		return nil, fmt.Errorf("设置 OPAQUE 密钥材料失败: %w", err)
	}
	des, err := conf.Deserializer()
	if err != nil {
		return nil, fmt.Errorf("初始化 OPAQUE 反序列化器失败: %w", err)
	}

	return &Opaque{
		conf:     conf,
		srv:      srv,
		des:      des,
		identity: []byte(opt.ServerIdentity),
		suite:    opt.Suite,
	}, nil
}

// Suite 返回套件标识（写入 user_e2ee.opaque_suite，登录时校验一致）
func (o *Opaque) Suite() string { return o.suite }

// ServerIdentity 返回服务端身份字节（随注册/登录响应对端协商）
func (o *Opaque) ServerIdentity() []byte { return o.identity }

// RegistrationResponse 处理客户端 RegistrationRequest，返回 RegistrationResponse 序列化字节
//
// credentialID 为 credential_identifier（本服务固定用 user_xid），注册与登录必须一致。
func (o *Opaque) RegistrationResponse(regRequest []byte, credentialID string) ([]byte, error) {
	req, err := o.des.RegistrationRequest(regRequest)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrOpaqueMessage, err)
	}
	resp, err := o.srv.RegistrationResponse(req, []byte(credentialID), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrOpaqueMessage, err)
	}
	return resp.Serialize(), nil
}

// ValidateRegistrationRecord 校验客户端上传的 RegistrationRecord 结构合法（不解析密文内容）
func (o *Opaque) ValidateRegistrationRecord(record []byte) error {
	if _, err := o.des.RegistrationRecord(record); err != nil {
		return fmt.Errorf("%w: %v", ErrOpaqueMessage, err)
	}
	return nil
}

// LoginStart 处理 KE1，返回 KE2 与待校验的 ClientMAC / SessionSecret
//
// 参数：
//   - ke1: 客户端 KE1 序列化字节
//   - record: user_e2ee.opaque_record；为空表示未知用户，走伪记录（防账号枚举）
//   - credentialID: credential_identifier（真实用户为 user_xid；伪记录用临时 xid）
//
// 返回：
//   - []byte: KE2 序列化字节
//   - []byte: ClientMAC（LoginFinish 校验用，仅存 Redis 短态）
//   - []byte: SessionSecret（仅存 Redis 短态，登录成功后可扩展为会话绑定）
//   - error: 报文不合法或协议执行失败
func (o *Opaque) LoginStart(ke1, record []byte, credentialID string) ([]byte, []byte, []byte, error) {
	ke1Msg, err := o.des.KE1(ke1)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: %v", ErrOpaqueMessage, err)
	}

	var clientRecord *opaque.ClientRecord
	if len(record) == 0 {
		// 未知用户：生成结构合法的伪记录；双方身份同取临时 credentialID，保证 KE2 与后续失败路径一致
		clientRecord, err = o.conf.GetFakeRecord([]byte(credentialID))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%w: %v", ErrOpaqueAuth, err)
		}
	} else {
		regRecord, err := o.des.RegistrationRecord(record)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%w: %v", ErrOpaqueMessage, err)
		}
		clientRecord = &opaque.ClientRecord{
			CredentialIdentifier: []byte(credentialID),
			RegistrationRecord:   regRecord,
		}
	}
	// ClientIdentity 必须显式写回：库在 identity 为空时退化为客户端公钥，
	// 会与客户端使用的 user_xid 不一致而导致全部 KE3 校验失败。
	clientRecord.ClientIdentity = []byte(credentialID)

	ke2, out, err := o.srv.GenerateKE2(ke1Msg, clientRecord)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: %v", ErrOpaqueMessage, err)
	}
	return ke2.Serialize(), out.ClientMAC, out.SessionSecret, nil
}

// LoginFinish 校验 KE3 中的客户端 MAC
//
// expectedClientMAC 取自 LoginStart 返回并暂存在 Redis 的短态。
func (o *Opaque) LoginFinish(ke3, expectedClientMAC []byte) error {
	ke3Msg, err := o.des.KE3(ke3)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrOpaqueMessage, err)
	}
	if err := o.srv.LoginFinish(ke3Msg, expectedClientMAC); err != nil {
		return fmt.Errorf("%w: %v", ErrOpaqueAuth, err)
	}
	return nil
}
