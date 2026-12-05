package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	dbmodel "github.com/gangantongxue/GanRAG/pkg/db/model/ganrag_user"
	"github.com/gangantongxue/GanRAG/pkg/eid"
)

// newTestStore 用 SQLite 临时文件库构造测试 Store
//
// 表结构由 AutoMigrate 按生成模型创建（MySQL 侧 DDL 走 pkg/db 迁移，
// 此处只验证查询与事务逻辑，保持 go test 无需外部依赖）。
//
// 返回：
//   - *Store: 数据访问层实例
//   - *gorm.DB: 底层连接（用例做直接断言）
func newTestStore(t *testing.T) (*Store, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")), &gorm.Config{
		TranslateError: true,
		// 测试静默 SQL 日志（record not found 等为预期分支）
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	if err := db.AutoMigrate(&dbmodel.User{}, &dbmodel.Session{}, &dbmodel.UserFollow{}, &dbmodel.UserE2ee{}); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	// 对齐迁移 0002_sessions 的组合唯一索引（AutoMigrate 从模型标签推不出组合唯一索引）
	if err := db.Exec("CREATE UNIQUE INDEX uk_sessions_user_device ON sessions (user_id, device_id)").Error; err != nil {
		t.Fatalf("建 sessions 唯一索引失败: %v", err)
	}
	return New(db), db
}

// mustCreateUser 创建测试用户并返回用户行（email 用 name 拼装，展示名同名）
func mustCreateUser(t *testing.T, s *Store, name string) *dbmodel.User {
	t.Helper()
	u, err := s.CreateUserWithE2EE(context.Background(), name+"@example.com", name, eid.New(eid.User), testE2EERow(name))
	if err != nil {
		t.Fatalf("CreateUserWithE2EE(%s) 错误: %v", name, err)
	}
	return u
}

// testE2EERow 构造结构合法的 user_e2ee 行（store 层不解析密文，仅校验落库）
func testE2EERow(name string) *dbmodel.UserE2ee {
	return &dbmodel.UserE2ee{
		OpaqueRecord:     []byte("record-" + name),
		OpaqueSuite:      "test-suite",
		KeyBundle:        []byte("bundle-" + name),
		KeyBundleNonce:   make([]byte, 12),
		KeyBundleVersion: 1,
		RecoveryBundle:   []byte("recovery-" + name),
		RecoveryNonce:    make([]byte, 12),
		RecoverySalt:     make([]byte, 16),
		RecoveryVersion:  1,
		Ed25519PublicKey: []byte(name),
		X25519PublicKey:  []byte(name),
	}
}

// TestCreateUser 验证创建用户、xid 生成、邮箱唯一性与认证材料落库
func TestCreateUser(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	xid := eid.New(eid.User)
	u, err := s.CreateUserWithE2EE(ctx, "alice@example.com", "alice", xid, testE2EERow("alice"))
	if err != nil {
		t.Fatalf("CreateUserWithE2EE() 错误: %v", err)
	}
	if u.ID <= 0 {
		t.Errorf("ID = %d，期望自增主键 > 0", u.ID)
	}
	if !eid.Match(u.Xid, eid.User) || u.Xid != xid {
		t.Errorf("Xid = %q，期望预生成值 %q", u.Xid, xid)
	}
	if u.Status != StatusNormal {
		t.Errorf("Status = %d，期望 %d", u.Status, StatusNormal)
	}
	if u.CreatedAt.IsZero() || u.UpdatedAt.IsZero() {
		t.Error("创建/更新时间不应为零值")
	}
	e, err := s.GetE2EEByUserID(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetE2EEByUserID() 错误: %v", err)
	}
	if e.UserXid != u.Xid || string(e.OpaqueRecord) != "record-alice" {
		t.Errorf("认证材料 = %+v，期望绑定用户并落库 record-alice", e)
	}

	// 重复邮箱
	if _, err := s.CreateUserWithE2EE(ctx, "alice@example.com", "alice2", eid.New(eid.User), testE2EERow("alice2")); !errors.Is(err, ErrEmailTaken) {
		t.Errorf("重复注册错误 = %v，期望 ErrEmailTaken", err)
	}
}

// TestGetUser 验证按 ID / xid / 邮箱查询与未命中映射
func TestGetUser(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	u := mustCreateUser(t, s, "bob")
	id := u.ID

	byID, err := s.GetUserByID(ctx, id)
	if err != nil {
		t.Fatalf("GetUserByID() 错误: %v", err)
	}
	if byID.Username != "bob" {
		t.Errorf("Username = %q，期望 bob", byID.Username)
	}

	byXID, err := s.GetUserByXID(ctx, byID.Xid)
	if err != nil {
		t.Fatalf("GetUserByXID() 错误: %v", err)
	}
	if byXID.ID != id {
		t.Errorf("ID = %d，期望 %d", byXID.ID, id)
	}

	byEmail, err := s.GetUserByEmail(ctx, "bob@example.com")
	if err != nil {
		t.Fatalf("GetUserByEmail() 错误: %v", err)
	}
	if byEmail.ID != id {
		t.Errorf("ID = %d，期望 %d", byEmail.ID, id)
	}

	if _, err := s.GetUserByID(ctx, 99999); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("不存在 ID 错误 = %v，期望 ErrUserNotFound", err)
	}
	if _, err := s.GetUserByXID(ctx, eid.New(eid.User)); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("不存在 xid 错误 = %v，期望 ErrUserNotFound", err)
	}
	if _, err := s.GetUserByEmail(ctx, "ghost@example.com"); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("不存在邮箱错误 = %v，期望 ErrUserNotFound", err)
	}
}

// TestReplaceE2EE 验证改密事务：替换 record/key bundle + 吊销全部会话 + 恢复码保持不变
func TestReplaceE2EE(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	u := mustCreateUser(t, s, "carol")
	id := u.ID
	old, err := s.GetE2EEByUserID(ctx, id)
	if err != nil {
		t.Fatalf("GetE2EEByUserID() 错误: %v", err)
	}

	// 两个设备的活跃会话
	for i, h := range []string{"hash-rt-1", "hash-rt-2"} {
		if err := s.UpsertSession(ctx, id, u.Xid, eid.New(eid.Device), "", h, time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("UpsertSession(%d) 错误: %v", i, err)
		}
	}

	upd := &E2EEKeyBundleUpdate{
		RegistrationRecord: []byte("new-record"),
		OpaqueSuite:        "test-suite",
		KeyBundle:          []byte("new-bundle"),
		KeyBundleNonce:     make([]byte, 12),
		KeyBundleVersion:   2,
		Ed25519PublicKey:   []byte("carol"),
		X25519PublicKey:    []byte("carol"),
	}
	if err := s.ReplaceE2EE(ctx, id, upd); err != nil {
		t.Fatalf("ReplaceE2EE() 错误: %v", err)
	}

	got, err := s.GetE2EEByUserID(ctx, id)
	if err != nil {
		t.Fatalf("GetE2EEByUserID() 错误: %v", err)
	}
	if string(got.OpaqueRecord) != "new-record" || string(got.KeyBundle) != "new-bundle" || got.KeyBundleVersion != 2 {
		t.Errorf("替换后认证材料 = %+v，期望新 record/bundle", got)
	}
	// 恢复码包装保持不变
	if string(got.RecoveryBundle) != string(old.RecoveryBundle) || string(got.RecoverySalt) != string(old.RecoverySalt) {
		t.Error("改密不应改变 recovery_bundle / recovery_salt")
	}
	for _, h := range []string{"hash-rt-1", "hash-rt-2"} {
		if _, err := s.GetSessionByTokenHash(ctx, h); !errors.Is(err, ErrSessionNotFound) {
			t.Errorf("改密后会话 %s 错误 = %v，期望已删除(ErrSessionNotFound)", h, err)
		}
	}

	// 用户不存在
	if err := s.ReplaceE2EE(ctx, 99999, upd); !errors.Is(err, ErrE2EENotFound) {
		t.Errorf("不存在用户改密错误 = %v，期望 ErrE2EENotFound", err)
	}
}

// TestUpsertSession_CleansExpired 验证惰性清理：建会话时删除该用户过期行
func TestUpsertSession_CleansExpired(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	u := mustCreateUser(t, s, "dave")
	id := u.ID

	// 直接插入一条已过期会话
	if err := db.Create(&dbmodel.Session{
		Xid: eid.New(eid.Session), UserID: id, UserXid: u.Xid, DeviceID: "dev-old",
		TokenHash: "expired-hash", ExpiresAt: time.Now().Add(-time.Hour),
	}).Error; err != nil {
		t.Fatalf("插入过期会话失败: %v", err)
	}

	if err := s.UpsertSession(ctx, id, u.Xid, "dev-fresh", "", "fresh-hash", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("UpsertSession() 错误: %v", err)
	}

	if _, err := s.GetSessionByTokenHash(ctx, "expired-hash"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("过期会话错误 = %v，期望被惰性清理", err)
	}
	if _, err := s.GetSessionByTokenHash(ctx, "fresh-hash"); err != nil {
		t.Errorf("新会话应存在: %v", err)
	}
}

// TestUpsertSession_SameDevice 验证同设备重登 upsert：不增行、token_hash 换新、revoked_at 清空
func TestUpsertSession_SameDevice(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	u := mustCreateUser(t, s, "frank")
	id := u.ID

	if err := s.UpsertSession(ctx, id, u.Xid, "dev-1", "旧设备信息", "hash-1", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("UpsertSession() 错误: %v", err)
	}
	first, err := s.GetSessionByTokenHash(ctx, "hash-1")
	if err != nil {
		t.Fatalf("GetSessionByTokenHash() 错误: %v", err)
	}

	// 模拟被踢下线后同设备重登：revoked_at 非空
	if err := db.Model(&dbmodel.Session{}).Where("id = ?", first.ID).
		Update("revoked_at", time.Now()).Error; err != nil {
		t.Fatalf("置 revoked_at 失败: %v", err)
	}

	if err := s.UpsertSession(ctx, id, u.Xid, "dev-1", "新设备信息", "hash-2", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("UpsertSession() 错误: %v", err)
	}

	var rows []dbmodel.Session
	if err := db.Where("user_id = ? AND device_id = ?", id, "dev-1").Find(&rows).Error; err != nil {
		t.Fatalf("查询会话失败: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("同设备重登后会话行数 = %d，期望 1（不增行）", len(rows))
	}
	got := rows[0]
	if got.TokenHash != "hash-2" || got.DeviceInfo != "新设备信息" {
		t.Errorf("upsert 后 token_hash/device_info = %q/%q，期望已覆盖", got.TokenHash, got.DeviceInfo)
	}
	if got.RevokedAt != nil {
		t.Errorf("upsert 后 revoked_at = %v，期望清空（重登复活）", got.RevokedAt)
	}
	if got.Xid != first.Xid {
		t.Errorf("upsert 后 xid = %q，期望保持 %q（不覆盖业务主键）", got.Xid, first.Xid)
	}
	if _, err := s.GetSessionByTokenHash(ctx, "hash-1"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("旧 hash 错误 = %v，期望不再命中", err)
	}
}

// TestRotateSession 验证轮换原地更新 token_hash、不增行、旧 hash 失效
func TestRotateSession(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	u := mustCreateUser(t, s, "erin")
	id := u.ID

	if err := s.UpsertSession(ctx, id, u.Xid, "dev-1", "", "old-hash", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("UpsertSession() 错误: %v", err)
	}
	old, err := s.GetSessionByTokenHash(ctx, "old-hash")
	if err != nil {
		t.Fatalf("GetSessionByTokenHash() 错误: %v", err)
	}

	// 轮换：原地更新 token_hash
	if err := s.RotateSession(ctx, old, "new-hash", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("RotateSession() 错误: %v", err)
	}
	if _, err := s.GetSessionByTokenHash(ctx, "old-hash"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("旧 hash 错误 = %v，期望不再命中（按无效拒绝）", err)
	}
	if _, err := s.GetSessionByTokenHash(ctx, "new-hash"); err != nil {
		t.Errorf("新 hash 应命中: %v", err)
	}
	// 不增行：仍是单设备单行
	var n int64
	if err := db.Model(&dbmodel.Session{}).Where("user_id = ?", id).Count(&n).Error; err != nil {
		t.Fatalf("统计会话行失败: %v", err)
	}
	if n != 1 {
		t.Errorf("会话行数 = %d，期望 1（轮换不增行）", n)
	}

	// 旧会话行（token_hash 已变）再轮换：条件更新不命中，按无效拒绝
	if err := s.RotateSession(ctx, old, "another-hash", time.Now().Add(time.Hour)); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("陈旧行二次轮换错误 = %v，期望 ErrSessionNotFound", err)
	}
}

// TestDeleteUserSessions 验证只删目标用户会话
func TestDeleteUserSessions(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	u := mustCreateUser(t, s, "frank")
	other := mustCreateUser(t, s, "grace")

	for _, h := range []string{"rt-1", "rt-2"} {
		if err := s.UpsertSession(ctx, u.ID, u.Xid, eid.New(eid.Device), "", h, time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("UpsertSession() 错误: %v", err)
		}
	}
	if err := s.UpsertSession(ctx, other.ID, other.Xid, eid.New(eid.Device), "", "rt-other", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("UpsertSession() 错误: %v", err)
	}

	if err := DeleteUserSessions(ctx, s.q, u.ID); err != nil {
		t.Fatalf("DeleteUserSessions() 错误: %v", err)
	}
	for _, h := range []string{"rt-1", "rt-2"} {
		if _, err := s.GetSessionByTokenHash(ctx, h); !errors.Is(err, ErrSessionNotFound) {
			t.Errorf("会话 %s 错误 = %v，期望已删除", h, err)
		}
	}
	// 其他用户的会话不受影响
	if _, err := s.GetSessionByTokenHash(ctx, "rt-other"); err != nil {
		t.Errorf("不应影响其他用户: %v", err)
	}
}
