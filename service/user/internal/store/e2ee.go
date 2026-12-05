// user_e2ee：OPAQUE 注册记录与 E2EE 密钥材料的数据访问
//
// 服务器只存密文与公开材料，绝不解析 key bundle / recovery bundle 内容
// （口径见 docs/e2ee.md §5.2）。每用户一行，改密原地替换。
package store

import (
	"context"
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"gorm.io/gorm"

	dbmodel "github.com/gangantongxue/GanRAG/pkg/db/model/ganrag_user"
	dbquery "github.com/gangantongxue/GanRAG/pkg/db/query/ganrag_user"
	"github.com/gangantongxue/GanRAG/pkg/errcode"
)

// ErrE2EENotFound 用户存在但缺少 OPAQUE 认证材料（数据不一致，属服务端内部错误）
var ErrE2EENotFound = errcode.New(errcode.CodeUserAuthFailed, codes.Internal, "认证材料缺失")

// E2EEKeyBundleUpdate 改密时替换的密钥材料字段
//
// recovery_bundle / recovery_nonce / recovery_salt / recovery_version 沿用旧值：
// 改密只更换 key bundle 的保护密钥，用户已保存的恢复码继续有效（docs/e2ee.md §8）。
type E2EEKeyBundleUpdate struct {
	RegistrationRecord []byte // 新密码的 OPAQUE RegistrationRecord
	OpaqueSuite        string // 套件标识（须与注册时一致）
	KeyBundle          []byte // 新 export_key 加密的 key bundle 密文
	KeyBundleNonce     []byte // 12 字节 nonce
	KeyBundleVersion   int32  // key bundle 版本
	Ed25519PublicKey   []byte // 长期签名公钥（身份密钥不变，应与旧值一致）
	X25519PublicKey    []byte // 长期协商公钥
}

// CreateUserWithE2EE 事务内创建用户并写入 OPAQUE 记录与密钥材料
//
// 参数：
//   - ctx: 上下文
//   - email: 邮箱（归一后值，调用方已校验格式）
//   - username: 展示名（可空，≤64 字符）
//   - xid: 预生成的用户业务主键 usr_<xid>（注册第一轮已返回客户端作为 OPAQUE client identity）
//   - e: user_e2ee 行（user_id / user_xid 由本方法填充）
//
// 返回：
//   - *dbmodel.User: 创建成功的用户
//   - error: 邮箱冲突返回 ErrEmailTaken，其余为数据库错误
func (s *Store) CreateUserWithE2EE(ctx context.Context, email, username, xid string, e *dbmodel.UserE2ee) (*dbmodel.User, error) {
	_, err := s.q.User.WithContext(ctx).Where(s.q.User.Email.Eq(email)).First()
	if err == nil {
		return nil, ErrEmailTaken
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	now := time.Now()
	u := &dbmodel.User{
		Xid:       xid,
		Email:     email,
		Username:  username,
		Status:    StatusNormal,
		CreatedAt: now,
		UpdatedAt: now,
	}
	e.UserXid = xid
	e.CreatedAt = now
	e.UpdatedAt = now

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(u).Error; err != nil {
			return err
		}
		e.UserID = u.ID
		return tx.Create(e).Error
	})
	if err != nil {
		// 并发下唯一索引冲突兜底（邮箱或 xid 重复）
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return nil, ErrEmailTaken
		}
		return nil, err
	}
	return u, nil
}

// GetE2EEByUserID 按用户自增 ID 查询认证材料（登录 / 改密使用）
//
// 返回：
//   - *dbmodel.UserE2ee: 认证材料行
//   - error: 未命中返回 ErrE2EENotFound（数据不一致）
func (s *Store) GetE2EEByUserID(ctx context.Context, userID int64) (*dbmodel.UserE2ee, error) {
	e, err := s.q.UserE2ee.WithContext(ctx).Where(s.q.UserE2ee.UserID.Eq(userID)).First()
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrE2EENotFound
	}
	if err != nil {
		return nil, err
	}
	return e, nil
}

// ReplaceE2EE 改密事务：替换 OPAQUE 记录与 key bundle，并吊销该用户全部会话
//
// recovery_* 字段保持不变（恢复码继续有效）。用户不存在或缺少认证材料时整体回滚。
//
// 参数：
//   - ctx: 上下文
//   - userID: 用户自增 ID
//   - upd: 新记录与密钥材料
//
// 返回：
//   - error: 认证材料缺失返回 ErrE2EENotFound，其余为数据库错误
func (s *Store) ReplaceE2EE(ctx context.Context, userID int64, upd *E2EEKeyBundleUpdate) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		q := dbquery.Use(tx)

		info, err := q.UserE2ee.WithContext(ctx).Where(q.UserE2ee.UserID.Eq(userID)).
			Updates(map[string]any{
				"opaque_record":      upd.RegistrationRecord,
				"opaque_suite":       upd.OpaqueSuite,
				"key_bundle":         upd.KeyBundle,
				"key_bundle_nonce":   upd.KeyBundleNonce,
				"key_bundle_version": upd.KeyBundleVersion,
				"ed25519_public_key": upd.Ed25519PublicKey,
				"x25519_public_key":  upd.X25519PublicKey,
				"updated_at":         time.Now(),
			})
		if err != nil {
			return err
		}
		if info.RowsAffected == 0 {
			return ErrE2EENotFound
		}
		// 改密成功后全部登录会话失效（沿用「改密后重新登录」语义，docs/e2ee.md §8）
		return DeleteUserSessions(ctx, q, userID)
	})
}
