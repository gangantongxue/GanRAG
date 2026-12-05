package server

import (
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alicebob/miniredis/v2"
	"github.com/bytemare/opaque"
	"github.com/glebarez/sqlite"
	"github.com/golang-jwt/jwt/v5"
	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	userv1 "github.com/gangantongxue/GanRAG/api/gen/user/v1"
	dbmodel "github.com/gangantongxue/GanRAG/pkg/db/model/ganrag_user"
	"github.com/gangantongxue/GanRAG/pkg/eid"
	"github.com/gangantongxue/GanRAG/service/user/internal/auth"
	"github.com/gangantongxue/GanRAG/service/user/internal/config"
	"github.com/gangantongxue/GanRAG/service/user/internal/store"
)

// 测试用 JWT 配置常量
const (
	testJWTSecret  = "test-secret"
	testJWTIssuer  = "ganrag-test"
	testAccessTTL  = 15 * time.Minute
	testRefreshTTL = 168 * time.Hour
)

// newTestHandler 构造挂载 SQLite 的 handler，并返回底层连接供用例直接改数据
//
// 表结构由 AutoMigrate 按生成模型创建，测试无需外部 MySQL（go test 保持自治）。
// OPAQUE 密钥材料按 DefaultConfiguration 现生成（与测试客户端同套件）。
//
// 返回：
//   - *Handler: 待测 handler
//   - *gorm.DB: 底层连接（直接 SQL 改状态 / 断言用）
//   - *miniredis.Miniredis: 内存 Redis（快进时钟绕过 60s 发送限频）
func newTestHandler(t *testing.T) (*Handler, *gorm.DB, *miniredis.Miniredis) {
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

	jwtCfg := config.JWTConfig{
		Secret:     testJWTSecret,
		Issuer:     testJWTIssuer,
		AccessTTL:  testAccessTTL,
		RefreshTTL: testRefreshTTL,
	}
	// 日志静默，避免测试输出刷屏
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	// 验证码组件挂 miniredis、邮件通道走 dev 降级（写日志），测试不依赖外部 Redis / SMTP
	mr := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return NewHandler(store.New(db), jwtCfg, auth.NewEmailCode(rdb), auth.NewMailer(config.MailConfig{}, log),
		newTestOpaqueServer(t), rdb, log), db, mr
}

// newTestOpaqueServer 生成一份 OPAQUE 服务端密钥材料并构造封装（测试专用，进程内有效）
func newTestOpaqueServer(t *testing.T) *auth.Opaque {
	t.Helper()
	conf := opaque.DefaultConfiguration()
	secret, public := conf.KeyGen()
	skm := &opaque.ServerKeyMaterial{
		PrivateKey:     secret,
		PublicKeyBytes: public.Encode(),
		OPRFGlobalSeed: conf.GenerateOPRFSeed(),
		Identity:       []byte(config.DefaultOpaqueServerIdentity),
	}
	op, err := auth.NewOpaque(auth.OpaqueOptions{
		KeyMaterial:    base64.StdEncoding.EncodeToString(skm.Encode()),
		ServerIdentity: config.DefaultOpaqueServerIdentity,
		Suite:          config.DefaultOpaqueSuite,
	})
	if err != nil {
		t.Fatalf("初始化测试 OPAQUE 服务端失败: %v", err)
	}
	return op
}

// mustIssueCode 生成并落库邮箱验证码，返回明文码（测试直接取码，跳过邮件通道）
//
// 先快进 miniredis 时钟 61s 过期发送限频键，用例内可对同邮箱反复取码。
func mustIssueCode(t *testing.T, h *Handler, mr *miniredis.Miniredis, scene, email string) string {
	t.Helper()
	mr.FastForward(time.Minute + time.Second)
	code, err := h.codes.Issue(context.Background(), scene, email)
	if err != nil {
		t.Fatalf("Issue(%s, %s) 错误: %v", scene, email, err)
	}
	return code
}

// mustRegister 注册用户，失败则终止测试（自动先取邮箱验证码）
func mustRegister(t *testing.T, h *Handler, mr *miniredis.Miniredis, email, username, password string) (*userv1.User, *userv1.E2EEKeyBundle) {
	t.Helper()
	code := mustIssueCode(t, h, mr, auth.SceneRegister, email)
	return newOpaqueTester(t).register(t, context.Background(), h, email, code, username, password)
}

// assertCode 断言 gRPC 错误码
func assertCode(t *testing.T, err error, want codes.Code, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: 期望错误 %v，实际成功", what, want)
	}
	if got := status.Code(err); got != want {
		t.Errorf("%s: 错误码 = %v，期望 %v（err=%v）", what, got, want, err)
	}
}

// genKE1 生成有效 KE1（用于直接驱动 LoginStart 的用例）
func genKE1(t *testing.T, o *opaqueTester, password string) []byte {
	t.Helper()
	c, err := o.conf.Client()
	if err != nil {
		t.Fatalf("创建 OPAQUE 客户端失败: %v", err)
	}
	defer c.ClearState()
	ke1, err := c.GenerateKE1([]byte(password))
	if err != nil {
		t.Fatalf("GenerateKE1() 错误: %v", err)
	}
	return ke1.Serialize()
}

// TestRegister 校验注册：验证码前置、参数校验、邮箱冲突、xid 生成、密钥材料必填
func TestRegister(t *testing.T) {
	h, db, mr := newTestHandler(t)
	ctx := context.Background()
	o := newOpaqueTester(t)

	// 无验证码：先验码的防枚举设计（探测者拿不到码无法触达唯一性判断）
	_, err := h.RegisterStart(ctx, &userv1.RegisterStartRequest{
		Email: "alice@example.com", RegistrationRequest: genRegistrationRequest(t, o, "password123"),
	})
	assertCode(t, err, codes.Unauthenticated, "缺验证码")

	// 错误验证码
	_, err = h.RegisterStart(ctx, &userv1.RegisterStartRequest{
		Email: "alice@example.com", Code: "000000", RegistrationRequest: genRegistrationRequest(t, o, "password123"),
	})
	assertCode(t, err, codes.Unauthenticated, "坏验证码")

	// 缺少 OPAQUE 报文 / 报文不合法
	code := mustIssueCode(t, h, mr, auth.SceneRegister, "alice@example.com")
	_, err = h.RegisterStart(ctx, &userv1.RegisterStartRequest{Email: "alice@example.com", Code: code})
	assertCode(t, err, codes.InvalidArgument, "缺少 RegistrationRequest")
	code = mustIssueCode(t, h, mr, auth.SceneRegister, "alice@example.com")
	_, err = h.RegisterStart(ctx, &userv1.RegisterStartRequest{
		Email: "alice@example.com", Code: code, RegistrationRequest: []byte("not-a-point"),
	})
	assertCode(t, err, codes.InvalidArgument, "非法 RegistrationRequest")

	// 正常注册：不返回 token，xid 为对外标识
	u, kb := mustRegister(t, h, mr, "alice@example.com", "alice", "password123")
	if !eid.Match(u.Xid, eid.User) {
		t.Errorf("xid = %q，期望 usr_ 前缀业务主键", u.Xid)
	}
	if u.Email != "alice@example.com" || u.Username != "alice" {
		t.Errorf("email/username = %q/%q", u.Email, u.Username)
	}
	if u.Status != 1 {
		t.Errorf("status = %d，期望 1", u.Status)
	}
	// 回归：带 default:CURRENT_TIMESTAMP 的列创建后必须回填时间（曾返回零值）
	if u.CreatedAtUnix <= 0 || u.UpdatedAtUnix <= 0 {
		t.Errorf("createdAtUnix/updatedAtUnix = %d/%d，期望 > 0", u.CreatedAtUnix, u.UpdatedAtUnix)
	}
	// 密钥材料落库（服务器只存密文）
	var row dbmodel.UserE2ee
	if err := db.Where("user_xid = ?", u.Xid).First(&row).Error; err != nil {
		t.Fatalf("查询 user_e2ee 失败: %v", err)
	}
	if string(row.KeyBundle) != string(kb.KeyBundle) || row.OpaqueSuite != config.DefaultOpaqueSuite {
		t.Errorf("user_e2ee 落库不符: suite=%q", row.OpaqueSuite)
	}

	// 邮箱冲突（持有效码才触达此分支）
	code = mustIssueCode(t, h, mr, auth.SceneRegister, "alice@example.com")
	_, err = h.RegisterStart(ctx, &userv1.RegisterStartRequest{
		Email: "alice@example.com", Code: code, RegistrationRequest: genRegistrationRequest(t, o, "password123"),
	})
	assertCode(t, err, codes.AlreadyExists, "重复邮箱")

	// 展示名过长：65 字符拒绝
	code = mustIssueCode(t, h, mr, auth.SceneRegister, "long65@example.com")
	_, err = h.RegisterStart(ctx, &userv1.RegisterStartRequest{
		Email: "long65@example.com", Code: code, Username: strings.Repeat("名", 65),
		RegistrationRequest: genRegistrationRequest(t, o, "password123"),
	})
	assertCode(t, err, codes.InvalidArgument, "展示名 65 字符")

	// 邮箱不合法
	for _, mail := range []string{"", "bad-email", "a@b"} {
		_, err := h.RegisterStart(ctx, &userv1.RegisterStartRequest{
			Email: mail, Code: "123456", RegistrationRequest: genRegistrationRequest(t, o, "password123"),
		})
		assertCode(t, err, codes.InvalidArgument, "非法邮箱 "+mail)
	}
}

// TestRegisterFinish_Validation 校验注册第二轮：待定态过期、密钥材料字段校验
func TestRegisterFinish_Validation(t *testing.T) {
	h, _, mr := newTestHandler(t)
	ctx := context.Background()
	o := newOpaqueTester(t)

	// 待定态不存在
	_, err := h.RegisterFinish(ctx, &userv1.RegisterFinishRequest{
		RegistrationId: "ghost", RegistrationRecord: randBytes(t, 64),
		KeyBundle: newTestKeyBundle(t, newTestIdentity(t)),
	})
	assertCode(t, err, codes.Aborted, "过期待定态")

	// 缺少恢复码包装（注册必填）
	code := mustIssueCode(t, h, mr, auth.SceneRegister, "nokb@example.com")
	regReq := genRegistrationRequest(t, o, "password123")
	start, err := h.RegisterStart(ctx, &userv1.RegisterStartRequest{
		Email: "nokb@example.com", Code: code, RegistrationRequest: regReq,
	})
	if err != nil {
		t.Fatalf("RegisterStart() 错误: %v", err)
	}
	kb := newTestKeyBundle(t, newTestIdentity(t))
	kb.RecoveryBundle = nil
	_, err = h.RegisterFinish(ctx, &userv1.RegisterFinishRequest{
		RegistrationId: start.RegistrationId, RegistrationRecord: randBytes(t, 64), KeyBundle: kb,
	})
	assertCode(t, err, codes.InvalidArgument, "缺少 recovery_bundle")
}

// TestLogin 校验登录：成功签发双 token、凭证错误防枚举、禁用拒绝
func TestLogin(t *testing.T) {
	h, db, mr := newTestHandler(t)
	ctx := context.Background()
	o := newOpaqueTester(t)
	mustRegister(t, h, mr, "bob@example.com", "bob", "password123")

	// 邮箱不存在 / 密码错误：客户端本地校验失败，均不产生 token（防账号枚举）
	if _, err := o.login(h, "ghost@example.com", "password123", "", ""); err == nil {
		t.Error("不存在的用户应登录失败")
	}
	if _, err := o.login(h, "bob@example.com", "wrong-pass-1", "", ""); err == nil {
		t.Error("错误密码应登录失败")
	}

	// 服务端侧：两类失败（伪记录 vs 真实记录）都收到相同 KE3 拒绝消息
	ghost, err := h.LoginStart(ctx, &userv1.LoginStartRequest{Email: "ghost@example.com", Ke1: genKE1(t, o, "password123")})
	if err != nil {
		t.Fatalf("伪记录 LoginStart() 错误: %v", err)
	}
	_, ghostErr := h.LoginFinish(ctx, &userv1.LoginFinishRequest{LoginId: ghost.LoginId, Ke3: randBytes(t, 64)})
	real, err := h.LoginStart(ctx, &userv1.LoginStartRequest{Email: "bob@example.com", Ke1: genKE1(t, o, "password123")})
	if err != nil {
		t.Fatalf("LoginStart() 错误: %v", err)
	}
	_, realErr := h.LoginFinish(ctx, &userv1.LoginFinishRequest{LoginId: real.LoginId, Ke3: randBytes(t, 64)})
	assertCode(t, ghostErr, codes.Unauthenticated, "伪记录错误 KE3")
	assertCode(t, realErr, codes.Unauthenticated, "真实记录错误 KE3")
	// 两种失败必须返回完全相同的消息，否则泄露「邮箱是否已注册」
	if ghostErr.Error() != realErr.Error() {
		t.Errorf("防枚举失败：用户不存在消息 %q != 密码错误消息 %q", ghostErr.Error(), realErr.Error())
	}

	// 空参数 / 报文不合法
	_, err = h.LoginStart(ctx, &userv1.LoginStartRequest{Email: "", Ke1: nil})
	assertCode(t, err, codes.InvalidArgument, "空参数")
	_, err = h.LoginStart(ctx, &userv1.LoginStartRequest{Email: "bob@example.com", Ke1: []byte("bad")})
	assertCode(t, err, codes.InvalidArgument, "非法 KE1")

	// 正常登录：返回双 token 与有效期 + 密钥材料密文
	resp := o.mustLogin(t, h, "bob@example.com", "password123")
	if resp.AccessToken == "" || resp.RefreshToken == "" {
		t.Fatal("登录应返回 access 与 refresh token")
	}
	if resp.AccessExpiresIn != int64(testAccessTTL.Seconds()) || resp.RefreshExpiresIn != int64(testRefreshTTL.Seconds()) {
		t.Errorf("expires_in = %d/%d，期望 %d/%d",
			resp.AccessExpiresIn, resp.RefreshExpiresIn, int64(testAccessTTL.Seconds()), int64(testRefreshTTL.Seconds()))
	}
	if len(resp.KeyBundle) == 0 || resp.OpaqueSuite != config.DefaultOpaqueSuite {
		t.Errorf("登录应返回 key bundle 与套件标识: %+v", resp)
	}
	// access token 可用共享密钥验签（Gateway 契约），sub 为用户 xid 全串
	parsed, err := jwt.Parse(resp.AccessToken, func(t *jwt.Token) (any, error) {
		return []byte(testJWTSecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}))
	if err != nil || !parsed.Valid {
		t.Fatalf("access token 验签失败: %v", err)
	}
	claims := parsed.Claims.(jwt.MapClaims)
	if sub, _ := claims.GetSubject(); sub != resp.User.Xid {
		t.Errorf("sub = %q，期望 %q", sub, resp.User.Xid)
	}
	// refresh 只存哈希：库中查不到明文
	var count int64
	db.Model(&dbmodel.Session{}).Where("token_hash = ?", auth.HashRefreshToken(resp.RefreshToken)).Count(&count)
	if count != 1 {
		t.Errorf("库中应存 refresh 哈希 1 条，实际 %d", count)
	}

	// 禁用后登录拒绝（KE3 通过后返回 FailedPrecondition）
	if err := db.Exec("UPDATE users SET status = 0 WHERE email = ?", "bob@example.com").Error; err != nil {
		t.Fatalf("禁用用户失败: %v", err)
	}
	_, err = o.login(h, "bob@example.com", "password123", "", "")
	assertCode(t, err, codes.FailedPrecondition, "禁用用户登录")
}

// TestLogin_Device 校验设备 ID 方案 A：合法沿用、非法/空服务端生成、device_info 截断
func TestLogin_Device(t *testing.T) {
	h, db, mr := newTestHandler(t)
	mustRegister(t, h, mr, "grace@example.com", "grace", "password123")
	o := newOpaqueTester(t)

	// 合法设备码沿用并回填响应
	resp, err := o.login(h, "grace@example.com", "password123", "web_abc-123", "")
	if err != nil {
		t.Fatalf("Login() 错误: %v", err)
	}
	if resp.DeviceId != "web_abc-123" {
		t.Errorf("DeviceId = %q，期望沿用 web_abc-123", resp.DeviceId)
	}

	// 非法设备码不报错，换服务端生成（dev_ 前缀）
	resp, err = o.login(h, "grace@example.com", "password123", "bad id!", "")
	if err != nil {
		t.Fatalf("Login() 错误: %v", err)
	}
	if !strings.HasPrefix(resp.DeviceId, "dev_") {
		t.Errorf("非法设备码后 DeviceId = %q，期望服务端生成 dev_ 前缀", resp.DeviceId)
	}

	// device_info 超长截断到 255 字符
	resp, err = o.login(h, "grace@example.com", "password123", "web_abc-123", strings.Repeat("长", 300))
	if err != nil {
		t.Fatalf("Login() 错误: %v", err)
	}
	var info string
	if err := db.Raw("SELECT device_info FROM sessions WHERE device_id = ?", resp.DeviceId).Scan(&info).Error; err != nil {
		t.Fatalf("查询 device_info 失败: %v", err)
	}
	if n := utf8.RuneCountInString(info); n != 255 {
		t.Errorf("device_info 长度 = %d，期望 255", n)
	}
}

// TestLoginLockout 校验同邮箱失败退避：窗口内尝试超过阈值后 LoginStart 拒绝
func TestLoginLockout(t *testing.T) {
	h, _, mr := newTestHandler(t)
	ctx := context.Background()
	o := newOpaqueTester(t)
	mustRegister(t, h, mr, "lock@example.com", "lock", "password123")

	// 前 loginFailMax 次尝试允许（每次都会生成 KE2）
	for i := 0; i < loginFailMax; i++ {
		if _, err := h.LoginStart(ctx, &userv1.LoginStartRequest{
			Email: "lock@example.com", Ke1: genKE1(t, o, "wrong-pass"),
		}); err != nil {
			t.Fatalf("第 %d 次尝试不应被拒绝: %v", i+1, err)
		}
	}
	// 第 loginFailMax+1 次拒绝
	_, err := h.LoginStart(ctx, &userv1.LoginStartRequest{
		Email: "lock@example.com", Ke1: genKE1(t, o, "wrong-pass"),
	})
	assertCode(t, err, codes.ResourceExhausted, "失败次数超限")

	// 成功登录清零计数
	mr.FastForward(loginFailWindow + time.Second)
	if _, err := h.LoginStart(ctx, &userv1.LoginStartRequest{
		Email: "lock@example.com", Ke1: genKE1(t, o, "password123"),
	}); err != nil {
		t.Fatalf("窗口过期后应允许尝试: %v", err)
	}
}

// TestRefresh 校验刷新：原地轮换、旧 token 复用按无效拒绝、过期拒绝
func TestRefresh(t *testing.T) {
	h, _, mr := newTestHandler(t)
	ctx := context.Background()
	mustRegister(t, h, mr, "carol@example.com", "carol", "password123")
	login := newOpaqueTester(t).mustLogin(t, h, "carol@example.com", "password123")

	// 正常轮换：返回新对，且与旧对不同
	resp1, err := h.Refresh(ctx, &userv1.RefreshRequest{RefreshToken: login.RefreshToken})
	if err != nil {
		t.Fatalf("Refresh() 错误: %v", err)
	}
	if resp1.RefreshToken == login.RefreshToken {
		t.Error("轮换应签发全新的 refresh token")
	}

	// 旧 refresh 复用（原地轮换后哈希不命中）：按无效拒绝，不做重用检测
	_, err = h.Refresh(ctx, &userv1.RefreshRequest{RefreshToken: login.RefreshToken})
	assertCode(t, err, codes.Unauthenticated, "重用旧 token")

	// 轮换出的新 token 不受影响（区别于旧「吊销全部」语义）
	if _, err := h.Refresh(ctx, &userv1.RefreshRequest{RefreshToken: resp1.RefreshToken}); err != nil {
		t.Errorf("轮换后的新 token 应可用: %v", err)
	}

	// 伪造 token
	_, err = h.Refresh(ctx, &userv1.RefreshRequest{RefreshToken: "forged-token"})
	assertCode(t, err, codes.Unauthenticated, "伪造 token")

	// 空参数
	_, err = h.Refresh(ctx, &userv1.RefreshRequest{RefreshToken: ""})
	assertCode(t, err, codes.InvalidArgument, "空 token")

	// 自然过期：写入已过期会话（绕过轮换），刷新拒绝
	if err := h.st.UpsertSession(ctx, 1, eid.New(eid.User), eid.New(eid.Device), "",
		auth.HashRefreshToken("expired-rt"), time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("写入过期会话失败: %v", err)
	}
	_, err = h.Refresh(ctx, &userv1.RefreshRequest{RefreshToken: "expired-rt"})
	assertCode(t, err, codes.Unauthenticated, "过期 token")
}

// TestGetUser 校验查询用户：xid 校验、不存在、正常返回
func TestGetUser(t *testing.T) {
	h, _, mr := newTestHandler(t)
	ctx := context.Background()
	u, _ := mustRegister(t, h, mr, "dave@example.com", "dave", "password123")

	// xid 缺失 / 非法 / 跨实体串用
	for _, x := range []string{"", "not-a-xid", eid.New(eid.Session)} {
		_, err := h.GetUser(ctx, &userv1.GetUserRequest{Xid: x})
		assertCode(t, err, codes.InvalidArgument, "非法 xid "+x)
	}

	// 合法但不存在
	_, err := h.GetUser(ctx, &userv1.GetUserRequest{Xid: eid.New(eid.User)})
	assertCode(t, err, codes.NotFound, "不存在的用户")

	resp, err := h.GetUser(ctx, &userv1.GetUserRequest{Xid: u.Xid})
	if err != nil {
		t.Fatalf("GetUser() 错误: %v", err)
	}
	if resp.User.Email != "dave@example.com" || resp.User.Xid != u.Xid {
		t.Errorf("返回用户 = %+v", resp.User)
	}
	if resp.User.CreatedAtUnix <= 0 || resp.User.UpdatedAtUnix <= 0 {
		t.Error("时间戳不应为 0")
	}
}

// TestChangePassword 校验改密：参数、旧密码错误、成功后会话全删且旧密码作废、身份公钥不可更换
func TestChangePassword(t *testing.T) {
	h, db, mr := newTestHandler(t)
	ctx := context.Background()
	o := newOpaqueTester(t)
	u, _ := mustRegister(t, h, mr, "erin@example.com", "erin", "old-pass-123")
	login := o.mustLogin(t, h, "erin@example.com", "old-pass-123")

	// xid 缺失 / 票据缺失
	_, err := h.ChangePasswordStart(ctx, &userv1.ChangePasswordStartRequest{UserXid: "", Ke1: genKE1(t, o, "old-pass-123")})
	assertCode(t, err, codes.InvalidArgument, "缺少 user_xid")
	_, err = h.ChangePasswordCommit(ctx, &userv1.ChangePasswordCommitRequest{
		UserXid: u.Xid, ChangeId: "ghost", RegistrationRecord: randBytes(t, 64),
		KeyBundle: newTestKeyBundle(t, newTestIdentity(t)),
	})
	assertCode(t, err, codes.Unauthenticated, "票据不存在")

	// 用户不存在（user_xid 来自 token，失效说明凭证陈旧）
	_, err = h.ChangePasswordStart(ctx, &userv1.ChangePasswordStartRequest{UserXid: eid.New(eid.User), Ke1: genKE1(t, o, "old-pass-123")})
	assertCode(t, err, codes.Unauthenticated, "用户不存在")

	// 旧密码错误：客户端本地失败
	id := newTestIdentity(t)
	if err := o.changePassword(t, h, u.Xid, "wrong-pass-1", "new-pass-123", id); err == nil {
		t.Error("旧密码错误应失败")
	}

	// 正常改密：需用注册时同一对长期身份公钥
	var row dbmodel.UserE2ee
	if err := db.Where("user_xid = ?", u.Xid).First(&row).Error; err != nil {
		t.Fatalf("查询 user_e2ee 失败: %v", err)
	}
	oldIdentity := testIdentity{Ed25519PublicKey: row.Ed25519PublicKey, X25519PublicKey: row.X25519PublicKey}
	if err := o.changePassword(t, h, u.Xid, "old-pass-123", "new-pass-123", oldIdentity); err != nil {
		t.Fatalf("ChangePassword() 错误: %v", err)
	}

	// 改密后：全部会话删除
	_, err = h.Refresh(ctx, &userv1.RefreshRequest{RefreshToken: login.RefreshToken})
	assertCode(t, err, codes.Unauthenticated, "改密后的旧 refresh")

	// 旧密码不可登录，新密码可登录
	if _, err := o.login(h, "erin@example.com", "old-pass-123", "", ""); err == nil {
		t.Error("旧密码不应再能登录")
	}
	newLogin := o.mustLogin(t, h, "erin@example.com", "new-pass-123")
	if newLogin.User.Xid != u.Xid {
		t.Errorf("新密码登录返回用户 = %+v", newLogin.User)
	}
}

// TestChangePassword_PubkeyMismatch 校验改密不允许更换长期身份公钥
func TestChangePassword_PubkeyMismatch(t *testing.T) {
	h, _, mr := newTestHandler(t)
	ctx := context.Background()
	o := newOpaqueTester(t)
	u, _ := mustRegister(t, h, mr, "swap@example.com", "swap", "old-pass-123")

	// 手工走完前两轮，提交时用另一对公钥
	c1, err := o.conf.Client()
	if err != nil {
		t.Fatalf("创建客户端失败: %v", err)
	}
	defer c1.ClearState()
	ke1, err := c1.GenerateKE1([]byte("old-pass-123"))
	if err != nil {
		t.Fatalf("GenerateKE1() 错误: %v", err)
	}
	start, err := h.ChangePasswordStart(ctx, &userv1.ChangePasswordStartRequest{UserXid: u.Xid, Ke1: ke1.Serialize()})
	if err != nil {
		t.Fatalf("ChangePasswordStart() 错误: %v", err)
	}
	ke2, err := o.des.KE2(start.Ke2)
	if err != nil {
		t.Fatalf("解析 KE2 失败: %v", err)
	}
	ke3, _, _, err := c1.GenerateKE3(ke2, []byte(start.ClientIdentity), []byte(start.ServerIdentity))
	if err != nil {
		t.Fatalf("GenerateKE3() 错误: %v", err)
	}
	c2, err := o.conf.Client()
	if err != nil {
		t.Fatalf("创建客户端失败: %v", err)
	}
	defer c2.ClearState()
	regReq, err := c2.RegistrationInit([]byte("new-pass-123"))
	if err != nil {
		t.Fatalf("RegistrationInit() 错误: %v", err)
	}
	finish, err := h.ChangePasswordFinish(ctx, &userv1.ChangePasswordFinishRequest{
		UserXid: u.Xid, ChangeId: start.ChangeId,
		Ke3: ke3.Serialize(), RegistrationRequest: regReq.Serialize(),
	})
	if err != nil {
		t.Fatalf("ChangePasswordFinish() 错误: %v", err)
	}
	regResp, err := o.des.RegistrationResponse(finish.RegistrationResponse)
	if err != nil {
		t.Fatalf("解析 RegistrationResponse 失败: %v", err)
	}
	record, _, err := c2.RegistrationFinalize(regResp, []byte(start.ClientIdentity), []byte(start.ServerIdentity))
	if err != nil {
		t.Fatalf("RegistrationFinalize() 错误: %v", err)
	}
	_, err = h.ChangePasswordCommit(ctx, &userv1.ChangePasswordCommitRequest{
		UserXid: u.Xid, ChangeId: start.ChangeId, RegistrationRecord: record.Serialize(),
		KeyBundle: newTestKeyBundle(t, newTestIdentity(t)), // 全新公钥 → 应拒绝
	})
	assertCode(t, err, codes.InvalidArgument, "更换长期身份公钥")
}

// TestSendEmailCode 校验发码：参数校验、正常空响应（防枚举）、60s 限频
func TestSendEmailCode(t *testing.T) {
	h, _, _ := newTestHandler(t)
	ctx := t.Context()

	// 邮箱 / 场景不合法
	_, err := h.SendEmailCode(ctx, &userv1.SendEmailCodeRequest{Email: "bad-email", Scene: auth.SceneRegister})
	assertCode(t, err, codes.InvalidArgument, "邮箱格式不合法")
	_, err = h.SendEmailCode(ctx, &userv1.SendEmailCodeRequest{Email: "a@b.com", Scene: "login"})
	assertCode(t, err, codes.InvalidArgument, "场景不合法")

	// 正常发送：空响应（不回传细节）
	resp, err := h.SendEmailCode(ctx, &userv1.SendEmailCodeRequest{Email: "User@Example.com", Scene: auth.SceneRegister})
	if err != nil {
		t.Fatalf("SendEmailCode() 错误: %v", err)
	}
	if resp == nil {
		t.Fatal("SendEmailCode() 返回 nil")
	}

	// 60s 内同邮箱重发触发限频（不分场景）
	_, err = h.SendEmailCode(ctx, &userv1.SendEmailCodeRequest{Email: "user@example.com", Scene: auth.SceneResetPassword})
	assertCode(t, err, codes.ResourceExhausted, "60s 内重发")
}
