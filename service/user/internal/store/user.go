package store

import (
	"context"
	"errors"

	"gorm.io/gorm"

	dbmodel "github.com/gangantongxue/GanRAG/pkg/db/model/ganrag_user"
)

// GetUserByID 按自增 ID 查询用户（服务内部使用，如 sessions.user_id 关联回查）
//
// 参数：
//   - ctx: 上下文
//   - id: 用户自增 ID
//
// 返回：
//   - *dbmodel.User: 查询到的用户
//   - error: 目标不存在返回 ErrUserNotFound
func (s *Store) GetUserByID(ctx context.Context, id int64) (*dbmodel.User, error) {
	u, err := s.q.User.WithContext(ctx).Where(s.q.User.ID.Eq(id)).First()
	return mapUser(u, err)
}

// GetUserByXID 按业务主键查询用户（对外接口入参口径）
//
// 参数：
//   - ctx: 上下文
//   - xid: 用户业务主键 usr_<xid> 全串（调用方已用 eid.Match 校验）
//
// 返回：
//   - *dbmodel.User: 查询到的用户
//   - error: 目标不存在返回 ErrUserNotFound
func (s *Store) GetUserByXID(ctx context.Context, xid string) (*dbmodel.User, error) {
	u, err := s.q.User.WithContext(ctx).Where(s.q.User.Xid.Eq(xid)).First()
	return mapUser(u, err)
}

// GetUserByEmail 按邮箱查询用户（登录标识，走唯一索引）
//
// 参数：
//   - ctx: 上下文
//   - email: 邮箱（归一后值）
//
// 返回：
//   - *dbmodel.User: 查询到的用户
//   - error: 目标不存在返回 ErrUserNotFound
func (s *Store) GetUserByEmail(ctx context.Context, email string) (*dbmodel.User, error) {
	u, err := s.q.User.WithContext(ctx).Where(s.q.User.Email.Eq(email)).First()
	return mapUser(u, err)
}

// mapUser 归一化单条用户查询结果：未命中映射为 ErrUserNotFound
//
// 参数：
//   - u: 查询到的用户（未命中时为 nil）
//   - err: 查询错误
//
// 返回：
//   - *dbmodel.User: 查询到的用户
//   - error: 未命中返回 ErrUserNotFound，其余为数据库错误
func mapUser(u *dbmodel.User, err error) (*dbmodel.User, error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	return u, nil
}
