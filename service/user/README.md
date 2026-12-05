# User 服务

用户管理服务：注册、登录（双 token 签发）、token 轮换、用户信息查询、修改密码。
架构选型与接口设计详见 [docs/architecture.md](docs/architecture.md)（2026-10-09 定稿，同日实现）。

数据库部分（SQL 迁移、同步、gorm gen 生成的 model/query）在仓库全局包 [pkg/db](../../pkg/db/README.md)，
本服务通过 `import pkg/db` 与 `pkg/db/query/ganrag_user` 使用；SQL 修改规范见根 AGENTS.md。

## 运行前提

```bash
# 仓库根目录
cp .env.example .env   # 首次：生成随机密钥并填入（openssl rand 命令见模板注释）
task infra             # 启动 MySQL、Redis、Garage
task db-up             # 同步迁移（服务配置 auto_migrate=true 时启动也会自动执行）
```

环境变量**统一读仓库根 `.env`**（启动时自动加载，无需在本目录准备 `.env`；`-env` 可显式覆盖）：
`GANRAG_DATABASE_PASSWORD`（数据库）与 `GANRAG_JWT_SECRET`（JWT，必填）均已包含在根 `.env`。

## Task 命令

本服务的构建与运行由 Task 管理，脚本位于本服务 `scripts/` 目录（各服务独立维护，互不引用）。

```bash
task build                          # 编译到 bin/server-linux-amd64（默认 linux/amd64）
task build OS=windows ARCH=amd64    # 编译指定平台
task build-image                    # 构建镜像 ganrag/user:latest（自动先编译）
task build-image COPY_CONFIG=false  # 构建不含配置的镜像（运行时挂载）
task run                            # 前台启动容器
task run -- --detach                # 后台启动容器
task run -- --detach --mount-config # 用宿主机 configs/config.yaml 覆盖镜像内配置
task stop                           # 停止并删除容器
```

容器内访问 MySQL 需注入网络内主机名：

```bash
task run -- --detach --env GANRAG_DATABASE_HOST=ganrag-mysql --env-file ../../.env
```

在仓库根目录也可以统一操作：

```bash
task build -- user
task build-image -- user
task run -- user --detach
task stop
```

## 接口功能测试

```bash
go test ./... -count=1                 # bufconn gRPC 接口测试（真实协议 + SQLite，无需外部依赖）
./scripts/e2e.sh                       # 真实环境冒烟：注册/登录/刷新/改密全链路（OPAQUE）
```

`e2e.sh` 前置：`task infra` 启动 MySQL/Redis、仓库根 `.env` 已配置
（含 `GANRAG_OPAQUE_KEY_MATERIAL`，缺失时先 `go run ./cmd/keygen` 生成）、已安装 grpcurl；
脚本自行编译并启动服务（50051 端口需空闲），结束自动停止。
测试账号使用 `e2e_<时间戳>@example.com`，不自动清理（便于排查）。

## 本地调试（grpcurl）

```bash
go run ./cmd/keygen > /dev/null   # 首次：生成 OPAQUE 密钥材料，写入根 .env 的 GANRAG_OPAQUE_KEY_MATERIAL
go run ./cmd/server               # 在本目录启动（需 MySQL/Redis 已就绪）
grpcurl -plaintext -d '{"email":"demo@example.com","scene":"register"}' \
  localhost:50051 user.v1.UserService/SendEmailCode
grpcurl -plaintext localhost:50051 list   # 查看服务列表（已开反射）
```

> 注册/登录/改密是 OPAQUE 多轮流程，需客户端计算协议报文，无法用单条 grpcurl 完成；
> 真实环境联调用 `./scripts/e2e.sh`，协议级单测见 `go test ./internal/server/`。
