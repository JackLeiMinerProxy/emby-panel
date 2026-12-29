# Emby 用户自助管理面板（emby-panel）

独立的 Emby 用户自助管理面板：Go 标准库 `html/template` + htmx + Bootstrap 5（CDN），**不前后端分离**，单二进制内嵌全部模板与静态资源；PostgreSQL 存储；对接 **Emby 4.9.4.1**；面向 **Ubuntu** 部署。

## 功能总览

**管理员后台**
- 仪表盘：用户/白名单/即将到期/各状态求片/未使用卡密统计，额度与阈值概览，主密钥状态提示
- 用户管理：到期时间、白名单（永不过期）、并发配额（max_stream 同步 Emby Policy）、自定义月度求片额度、启用/禁用（同步 Emby）、封禁备注、批量操作（加时长/禁用/备注/白名单/并发/额度）
- 迁移同步：手动刷新拉取 Emby 用户列表；**只更新基础信息（emby_user_id/用户名/头像/管理员标记），绝不覆盖本地到期、白名单、配额、额度、已用计数、密码哈希与密文**；差异对比页支持合并入库/忽略/归档；新用户首次入库一次性发放首次赠送额度
- CSV 导入导出：UTF-8 带 BOM；导出双高危开关（bcrypt 哈希 / 解密明文，红色二次确认 + 审计）；导入两阶段（预览校验 → 事务入库），支持同步创建 Emby 用户与冲突策略
- 卡密：预设 30/90/180/365 天 + 自定义正整数天数，批量生成、复制/文本/CSV 导出、单条或批量作废；一张卡密只能兑换一次（事务 + 行锁）
- 求片管理：TMDB 搜索选条目（无分辨率选项）、状态流 已求片→下载中→已入库/已拒绝、管理员备注、重复求片拦截、状态变更 Webhook（预留 MoviePilot）
- 公告：站外/站内两条独立公告，独立启用与强制阅读开关，内容变更自动递增版本号重置全员阅读记录
- 全局审计：覆盖登录、激活、兑换、续费、配额/白名单/额度变更、密码操作、导入导出、解密导出、同步、公告、卡密、定时任务等，**只增不删**
- 系统配置：Emby 地址/API Key、TMDB Key、模板用户 ID、Webhook、月度默认额度、首次赠送、时效拦截阈值、检测周期、限流、会话时长、CSV 字段映射；管理员自身改密

**普通用户自助**
- 登录：优先本地 bcrypt；无本地密码走 Emby `AuthenticateByName` 兜底；只比对哈希，不读取密文
- 卡密激活（自定义用户名/密码，强制双存 bcrypt + AES-GCM）、自助兑换续费（叠加不覆盖；白名单只记日志）
- 自助改密（本地/Emby 两种模式，校验原密码，强制双存）
- 求片：TMDB 搜索选条目提交；后端强制校验时效阈值 → 额度；仅「已求片」可撤销并返还额度
- 我的求片（海报/状态/管理员回复）、本人信息（剩余天数或白名单·永不过期、额度用量、续费台账）、公告查看与强制阅读弹窗

## 核心业务规则

| 规则 | 说明 |
|---|---|
| 求片额度 | 生效额度 = 自定义额度(>0 优先) 或 全局月度默认；剩余 = 生效额度 + 首次赠送余额 − 当月已用 |
| 首次赠送 | 仅首次进面板发放一次（`is_first_gifted` 标记），月度重置不重复发放 |
| 时效拦截 | 非白名单且剩余天数 < 阈值（阈值>0）→ 拦截「账户即将到期，无法求片，请先续费」 |
| 白名单 | 免到期禁用、免时效拦截；**不豁免求片额度**；兑换只记日志不改配置 |
| 月度重置 | 每月 1 号清零全部用户当月已用计数（幂等标记，停机跨月自动补做） |
| 撤销返还 | 仅「已求片」状态可撤销并返还额度；下载中/已入库/已拒绝不可撤销 |
| 续费叠加 | 新到期 = max(当前时间, 旧到期) + 天数，不覆盖 |
| 兑换时长 | 一律以数据库 `valid_days` 为准，不信任前端 |

## 目录结构

```
emby-panel/
├── cmd/emby-panel/main.go        # 入口：配置加载、主密钥一次性打印、初始化、优雅关闭
├── internal/
│   ├── config/                   # 环境变量配置（密钥不入库）
│   ├── crypto/                   # bcrypt(cost12) + AES-256-GCM（密钥=SHA-256(主密钥)）
│   ├── csvutil/                  # CSV BOM 读写、公式注入防护、表头映射
│   ├── emby/                     # Emby 4.9.4.1 API 客户端（Policy/密码/禁用/头像/认证）
│   ├── models/                   # 数据模型与业务常量
│   ├── server/                   # HTTP 层：路由、鉴权/CSRF/限流/安全头中间件、
│   │                             #   全部管理员与用户处理器、定时调度器
│   ├── session/                  # 内存会话（Token/CSRF/过期清理）
│   ├── store/                    # PostgreSQL 数据层（pgxpool、事务、行锁）
│   ├── tmdb/                     # TMDB 搜索与条目复核
│   └── webhook/                  # 求片状态变更 Webhook（异步）
├── web/
│   ├── embed.go                  # go:embed 模板与静态资源
│   ├── templates/
│   │   ├── layout.html           # 基础布局（Bootstrap5/htmx CDN）
│   │   ├── pages/                # 15 个页面模板
│   │   ├── partials/             # 导航、分页
│   │   └── fragments/            # htmx 局部刷新片段
│   └── static/                   # app.css / app.js（公告强制阅读滚动监听等）
├── deploy/
│   ├── schema.sql                # 12 张表 + 索引 + 种子配置（幂等）
│   ├── emby-panel.service        # systemd 单元
│   └── env.example               # 环境变量样例
├── docs/                         # 部署/定时任务/迁移/公告/卡密/安全自检/CSV 说明
├── examples/                     # CSV 导入模板与导出示例
├── go.mod
└── Makefile
```

## 快速开始（Ubuntu）

```bash
# 1. 安装 PostgreSQL 并建库建用户（详见 docs/部署文档.md）
sudo apt install -y postgresql
sudo -u postgres psql -c "CREATE ROLE embypanel LOGIN PASSWORD '强密码';"
sudo -u postgres psql -c "CREATE DATABASE embypanel OWNER embypanel;"

# 2. 编译（需要 Go 1.22+；或 make linux 交叉编译后上传）
make build            # 本机二进制 bin/emby-panel
# make linux          # CGO_ENABLED=0 GOOS=linux GOARCH=amd64

# 3. 配置环境变量
sudo mkdir -p /etc/emby-panel
sudo cp deploy/env.example /etc/emby-panel/env
sudo nano /etc/emby-panel/env      # 填 PGPASSWORD、EMBY_URL、EMBY_API_KEY 等
sudo chmod 600 /etc/emby-panel/env

# 4. 首次启动：主密钥与初始管理员密码只打印一次，立即保存！
./bin/emby-panel
journalctl -u emby-panel -n 100    # systemd 方式查看一次性日志

# 5. 安装 systemd 服务
sudo cp deploy/emby-panel.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now emby-panel
```

访问 `http://服务器IP:4444`。生产环境务必按 `docs/部署文档.md` 配置 Nginx HTTPS 反代并设置 `SECURE_COOKIE=true`。

## 环境变量

| 变量 | 默认值 | 说明 |
|---|---|---|
| `LISTEN_ADDR` | `0.0.0.0:4444` | 监听地址，不硬编码端口 |
| `PGHOST` / `PGPORT` | `127.0.0.1` / `5432` | PostgreSQL 地址 |
| `PGUSER` / `PGDATABASE` | `embypanel` / `embypanel` | 数据库用户/库名 |
| `PGPASSWORD` | 无（必填） | 数据库密码，仅环境变量 |
| `PGSSLMODE` | `disable` | 本机部署 disable；远程建议 require |
| `PG_MAX_CONNS` / `PG_MIN_CONNS` | `10` / `2` | 连接池上下限 |
| `PANEL_MASTER_KEY` | 缺失时随机生成 | **26 位英文字母**；仅一次性打印 stdout，不入库不落盘 |
| `EMBY_URL` | 空 | Emby 地址（环境变量优先于后台保存值） |
| `EMBY_API_KEY` | 空 | Emby API Key（环境变量优先） |
| `EMBY_TEMPLATE_USER_ID` | 空 | 模板用户 ID，批量建用户复制其全部权限策略 |
| `TMDB_API_KEY` | 空 | TMDB v3 API Key（环境变量优先） |
| `WEBHOOK_URL` | 空 | 求片状态变更通知地址（预留 MoviePilot） |
| `SECURE_COOKIE` | `false` | HTTPS 部署设 `true` |
| `SCHEMA_FILE` | `deploy/schema.sql` | 启动时自动执行（幂等） |
| `BOOTSTRAP_ADMIN_USERNAME` | `admin` | 初始管理员用户名 |
| `BOOTSTRAP_ADMIN_PASSWORD` | 随机 16 位 | 初始管理员密码，仅一次性打印 |

**优先级约定**：环境变量 > 数据库系统配置。密钥类（PG 凭证、主密钥）只认环境变量；主密钥永不入库。

## 文档索引

- [部署文档](docs/部署文档.md)：PostgreSQL 安装建库授权、主密钥保管与丢失应急、systemd、Nginx HTTPS
- [定时任务说明](docs/定时任务说明.md)：到期检测 + 每月 1 号额度重置
- [迁移文档](docs/迁移文档.md)：同 Emby 实例哈希迁移 vs 跨实例明文完整迁移
- [公告功能说明](docs/公告功能说明.md)：双公告、版本号、强制阅读交互
- [卡密自定义天数说明](docs/卡密自定义天数说明.md)：生成规则、状态机、兑换事务
- [安全自检清单](docs/安全自检清单.md)：9 条硬性要求逐项对照
- [CSV 导入导出说明](docs/CSV导入导出说明.md)：字段、校验、示例

## 开发与测试

```bash
make tidy     # 整理依赖（GOPROXY 默认 https://goproxy.cn,direct）
make test     # 单元测试（crypto/csvutil/config/模板渲染/业务辅助函数）
make vet      # 静态检查
make build    # 本机构建
make linux    # Linux amd64 交叉编译（CGO_ENABLED=0）
```

技术栈：Go 1.22+（仅 `pgx/v5` 与 `golang.org/x/crypto` 两个直接依赖）、PostgreSQL 14+、htmx 1.9.12、Bootstrap 5.3.3（jsDelivr CDN）。