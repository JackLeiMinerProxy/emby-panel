# Emby 用户自助管理面板（emby-panel）

独立的 Emby 用户自助管理面板：Go 标准库 `html/template` + htmx + Bootstrap 5（CDN），**不前后端分离**，单二进制内嵌全部模板、静态资源与建表 SQL；**内嵌 PostgreSQL，零配置一键启动**；对接 **Emby 4.9.4.1**；面向 **Ubuntu** 部署（Windows/macOS 亦可运行）。

## 零配置启动（核心特性）

- **不需要安装 PostgreSQL**：程序用 [embedded-postgres](https://github.com/fergusstrange/embedded-postgres) 在进程内拉起 PostgreSQL 16，数据落在 `$DATA_DIR/pg`。
- **不需要任何必填环境变量**：空目录直接运行二进制即可监听 `0.0.0.0:4444`。
- **主密钥自动生成**：48 位 `A-Za-z0-9`（crypto/rand 均匀采样），写入 `$DATA_DIR/master.key`（权限 600），首次启动在 stdout 单独一行打印一次 `PANEL_MASTER_KEY=<48位>`，重启不再打印。
- **浏览器引导初始化**：管理员表为空时所有请求重定向 `/setup`，网页创建首位管理员（bcrypt 存储）；创建后 `/setup` 永久 404。
- **全部业务参数后台配置**：Emby 地址/API Key、模板用户 ID、TMDB Key、Webhook、额度、阈值、周期、限流、会话时长、CSV 字段映射全部存数据库，在「系统配置」页编辑保存。

## 功能总览

**管理员后台**
- 仪表盘：用户/白名单/即将到期/各状态求片/未使用卡密统计，额度与阈值概览，主密钥状态提示
- 用户管理：到期时间、白名单（永不过期）、并发配额（max_stream 同步 Emby Policy）、自定义月度求片额度、启用/禁用（同步 Emby）、封禁备注、批量操作（加时长/禁用/备注/白名单/并发/额度）
- 迁移同步：手动刷新拉取 Emby 用户列表；**只更新基础信息（emby_user_id/用户名/头像/管理员标记），绝不覆盖本地到期、白名单、配额、额度、已用计数、密码哈希与密文**；差异对比页支持合并入库/忽略/归档；新用户首次入库一次性发放首次赠送额度
- CSV 导入导出：UTF-8 带 BOM；导出双高危开关（bcrypt 哈希 / 解密明文，红色二次确认 + 审计）；导入两阶段（预览校验 → 事务入库），支持同步创建 Emby 用户与冲突策略
- 卡密：预设 30/90/180/365 天 + 自定义正整数天数，批量生成、复制/文本/CSV 导出、单条或批量作废；一张卡密只能兑换一次（事务 + 行锁）
- 求片管理：TMDB 搜索选条目（无分辨率选项）、状态流 已求片→下载中→已入库/已拒绝、管理员备注、重复求片拦截、状态变更 Webhook（预留 MoviePilot）
- 公告：站外/站内两条独立公告，独立启用与强制阅读开关，内容变更自动递增版本号重置全员阅读记录
- 全局审计：覆盖登录、激活、兑换、续费、配额/白名单/额度变更、密码操作、导入导出、解密导出、同步、公告、卡密、定时任务、主密钥生成、首位管理员创建等，**只增不删**
- 系统配置：Emby 地址/API Key、TMDB Key、模板用户 ID、Webhook、月度默认额度、首次赠送、时效拦截阈值、检测周期、限流、会话时长、CSV 字段映射；管理员自身改密

**普通用户自助**
- 登录：优先本地 bcrypt；无本地密码走 Emby `AuthenticateByName` 兜底；只比对哈希，不读取密文
- 卡密激活（自定义用户名/密码，强制双存 bcrypt + AES-GCM）、自助兑换续费（叠加不覆盖；白名单只记日志；到期禁用用户续费后自动恢复）
- 自助改密（本地/Emby 两种模式，校验原密码，强制双存；改密后吊销其他会话）
- 求片：TMDB 搜索选条目提交；后端强制校验时效阈值 → 额度；仅「已求片」可撤销并返还额度
- 我的求片（海报/状态/管理员回复）、本人信息（剩余天数或白名单·永不过期、额度用量、续费台账）、公告查看与强制阅读弹窗

## 核心业务规则

| 规则 | 说明 |
|---|---|
| 求片额度 | 生效额度 = 自定义额度(>0 优先) 或 全局月度默认；剩余 = 生效额度 + 首次赠送余额 − 当月已用 |
| 首次赠送 | 仅首次进面板发放一次（`is_first_gifted` 标记），月度重置不重复发放 |
| 时效拦截 | 非白名单且剩余天数 < 阈值（阈值>0）→ 拦截「账户即将到期，无法求片，请先续费」 |
| 白名单 | 免到期禁用、免时效拦截；**不豁免求片额度**；兑换只记日志不改配置 |
| 月度重置 | 每月清零全部用户当月已用计数（幂等标记，停机跨月自动补做） |
| 撤销返还 | 仅「已求片」状态可撤销并返还额度；下载中/已入库/已拒绝不可撤销 |
| 续费叠加 | 新到期 = max(当前时间, 旧到期) + 天数，不覆盖 |
| 兑换时长 | 一律以数据库 `valid_days` 为准，不信任前端 |
| 到期禁用 | `disabled_reason=expired` 的用户可「恢复模式」登录（仅兑换续费），续费后自动恢复 active 并同步 Emby |

## 一键安装/升级（Ubuntu 推荐）

仓库根目录提供 `install.sh`：自动安装依赖与 Go 工具链、拉取源码编译、创建专用用户 `embypanel`、配置 systemd 服务并启动，全程无需手动配置。

```bash
# 全新安装（服务器上执行；需 sudo）
git clone https://github.com/JackLeiMinerProxy/emby-panel.git
cd emby-panel && sudo bash install.sh

# 或下载单个脚本直接运行（无需克隆仓库）
curl -fsSL -o install.sh https://raw.githubusercontent.com/JackLeiMinerProxy/emby-panel/main/install.sh
sudo bash install.sh

# 已安装时：再次运行会询问是否升级；或直接升级
sudo bash install.sh --upgrade

# 非交互模式（自动确认全部提示）
sudo bash install.sh --yes
```

- **升级只替换二进制**：先编译再停服替换，失败自动回滚旧版本；数据目录 `/opt/emby-panel/data` 绝不触碰，主密钥不重新打印。
- 可选参数：`--repo URL`（自定义仓库）、`--branch 分支`、`--listen 地址:端口`（默认 `0.0.0.0:4444`）。
- 在解压的源码目录内运行则直接使用本地源码，不联网克隆；网络受限可先 `export https_proxy=http://127.0.0.1:7890`。
- 安装完成后按提示保存首次打印的主密钥，浏览器访问 `http://服务器IP:4444` 进入 `/setup` 创建首位管理员。

## 快速开始（手动部署）

```bash
# 1. 获取二进制（Ubuntu 服务器建议非 root 专用账户运行）
make linux                 # 开发机交叉编译，产出 bin/emby-panel
# 或直接下载发行版二进制

# 2. 空目录一键启动（无需安装 PostgreSQL、无需任何环境变量）
mkdir emby-panel && cd emby-panel
/path/to/emby-panel
# 首次启动 stdout 单独一行打印（立即完整复制保存！）：
#   PANEL_MASTER_KEY=<48位 A-Za-z0-9>
#   请完整复制本行并保存，重启后不再打印
# 密钥同时写入 ./data/master.key（权限 600），重启自动读取，不再打印。

# 3. 浏览器访问 http://服务器IP:4444
#    自动跳转 /setup → 创建首位管理员 → 跳转登录页
#    创建成功后 /setup 永久返回 404

# 4. 登录后进入「系统配置」页，填写并保存：
#    Emby 地址 / Emby API Key / 模板用户 ID / TMDB API Key / Webhook 等
#    全部存数据库，刷新/重启后仍生效。
```

> **Linux 禁止 root 运行**：内嵌 PostgreSQL 的 initdb/postgres 拒绝 root，程序启动时前置检测并给出清晰指引。请创建专用用户（见 `docs/部署文档.md`）。
>
> **首次启动需联网**下载 PostgreSQL 二进制（缓存到 `./data/pg-bin`，之后离线可用）；离线服务器可预置二进制或设置 `PG_BINARY_REPOSITORY_URL` 镜像，见部署文档。
>
> 默认 HTTP 即可用，不强制 HTTPS。公网部署建议自行加 TLS 反代并设 `SECURE_COOKIE=true`（可选，见部署文档）。

## 数据目录（默认 `./data`，可用 `DATA_DIR` 指定）

| 路径 | 内容 |
|---|---|
| `data/pg/` | 内嵌 PostgreSQL 数据目录（全部业务数据） |
| `data/pg-bin/` | PostgreSQL 二进制缓存（首次启动下载，可离线预置） |
| `data/pg-runtime/` | PG 运行时目录（每次启动重建，勿手动改） |
| `data/master.key` | 48 位主密钥（权限 600，**离线备份，丢失则存量密文不可解密**） |
| `data/pgpass` | 内嵌库随机密码（权限 600，程序内部管理，日志不打印） |
| `data/pg-embedded.log` | 内嵌 PG 自身日志（与面板 stdout 分离） |

备份 = 停进程后复制整个 `data/` 目录；`master.key` 另行离线备份。

## 环境变量（全部可选）

| 变量 | 默认值 | 说明 |
|---|---|---|
| `LISTEN_ADDR` | `0.0.0.0:4444` | 监听地址 |
| `DATA_DIR` | `./data` | 数据目录（数据库、主密钥、PG 二进制缓存） |
| `PANEL_MASTER_KEY` | 缺失时读 `master.key`，再缺失则自动生成 | 48 位 `A-Za-z0-9`；兼容旧版 26 位纯字母密钥（警告提示升级） |
| `EMBY_URL` / `EMBY_API_KEY` / `EMBY_TEMPLATE_USER_ID` | 空 | **可选覆盖**：非空时优先于数据库配置 |
| `TMDB_API_KEY` / `WEBHOOK_URL` | 空 | 可选覆盖，同上 |
| `SECURE_COOKIE` | `false` | HTTPS 部署设 `true`（同时自动附加 HSTS 头） |
| `SCHEMA_FILE` | 空（用内嵌 SQL） | 可选：指定外部建表脚本路径 |
| `PGHOST` 等 PG* | 空 | **可选调试**：显式设置 `PGHOST` 即切换外部 PostgreSQL 模式，不再启动内嵌库 |
| `PG_MAX_CONNS` / `PG_MIN_CONNS` | `10` / `2` | 连接池上下限 |
| `PG_BINARY_REPOSITORY_URL` | Maven Central | 内嵌 PG 二进制下载镜像（可选） |

**优先级约定**：环境变量 > 数据库系统配置（后台页面保存值）。密钥类（主密钥）只认环境变量或 `master.key` 文件，**永不入库**；内嵌库连接参数由程序内部生成管理。旧版 `BOOTSTRAP_ADMIN_*` 已废除——首位管理员一律通过 `/setup` 网页创建。

## 目录结构

```
emby-panel/
├── cmd/emby-panel/main.go        # 入口：零配置加载、主密钥一次性打印、内嵌 PG、/setup 引导、优雅关闭
├── internal/
│   ├── config/                   # 环境变量（全部可选）+ 主密钥加载/生成（master.key）
│   ├── crypto/                   # bcrypt(cost12) + AES-256-GCM（密钥=SHA-256(主密钥)）
│   ├── csvutil/                  # CSV BOM 读写、公式注入防护、表头映射
│   ├── db/                       # 内嵌 PostgreSQL 生命周期（embedded-postgres）
│   ├── emby/                     # Emby 4.9.4.1 API 客户端（Policy/密码/禁用/头像/认证）
│   ├── models/                   # 数据模型与业务常量
│   ├── server/                   # HTTP 层：路由、鉴权/CSRF/限流/安全头/setup 门禁中间件、
│   │                             #   全部管理员与用户处理器、定时调度器、登录失败锁定
│   ├── session/                  # 内存会话（Token/CSRF/过期清理/按用户吊销）
│   ├── store/                    # PostgreSQL 数据层（pgxpool、事务、行锁）
│   ├── tmdb/                     # TMDB 搜索与条目复核（错误脱敏、同主机重定向限制）
│   └── webhook/                  # 求片状态变更 Webhook（异步）
├── web/
│   ├── embed.go                  # go:embed 模板与静态资源
│   ├── templates/
│   │   ├── layout.html           # 基础布局（Bootstrap5/htmx CDN + SRI）
│   │   ├── pages/                # 16 个页面模板（含 setup.html）
│   │   ├── partials/             # 导航、分页
│   │   └── fragments/            # htmx 局部刷新片段
│   └── static/                   # app.css / app.js（公告强制阅读滚动监听等）
├── deploy/
│   ├── schema.sql                # 12 张表 + 索引 + CHECK 约束 + 种子配置（幂等）
│   ├── embed.go                  # go:embed schema.sql（空目录运行无需外部文件）
│   ├── migrations/               # 存量外部库升级脚本（001_security_fixes.sql）
│   ├── emby-panel.service        # systemd 单元（可选示例，非 root）
│   └── env.example               # 环境变量样例（全部可选）
├── docs/                         # 部署/定时任务/迁移/公告/卡密/安全自检/CSV 说明
├── examples/                     # CSV 导入模板与导出示例
├── install.sh                    # Ubuntu 一键安装/升级脚本（systemd、非 root、失败回滚）
├── go.mod
└── Makefile
```

## 文档索引

- [部署文档](docs/部署文档.md)：零配置启动、主密钥保管与丢失应急、非 root/systemd（可选）、离线预置、HTTPS（可选）、备份升级
- [定时任务说明](docs/定时任务说明.md)：到期检测与禁用对账 + 每月额度重置 + 到期禁用恢复模式
- [迁移文档](docs/迁移文档.md)：同 Emby 实例哈希迁移 vs 跨实例明文完整迁移 vs 外部库→内嵌库迁移
- [公告功能说明](docs/公告功能说明.md)：双公告、版本号、强制阅读交互
- [卡密自定义天数说明](docs/卡密自定义天数说明.md)：生成规则、状态机、兑换事务
- [安全自检清单](docs/安全自检清单.md)：9 条硬性要求逐项对照
- [CSV 导入导出说明](docs/CSV导入导出说明.md)：字段、校验、示例

## 开发与测试

```bash
make tidy     # 整理依赖（GOPROXY 默认 https://goproxy.cn,direct）
make test     # 单元测试（crypto/csvutil/config/session/tmdb/模板渲染/业务校验矩阵）
make vet      # 静态检查
make build    # 本机构建
make linux    # Linux amd64 交叉编译（CGO_ENABLED=0）
```

技术栈：Go 1.22+（直接依赖 `pgx/v5`、`golang.org/x/crypto`、`fergusstrange/embedded-postgres`）、内嵌 PostgreSQL 16、htmx 1.9.12、Bootstrap 5.3.3（jsDelivr CDN + SRI 完整性校验）。