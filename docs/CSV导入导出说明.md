# CSV 导入导出说明

全部 CSV 为 **UTF-8 带 BOM**，Excel 双击直接打开不乱码。
导出文件名统一 `名称_YYYYMMDD.csv`。所有导出接口仅管理员可访问。

## 1. 用户导入（两阶段：预览 → 入库）

入口：迁移同步页 `/admin/import`。先下载标准模板（页面按钮或
`examples/import_template.csv`），上传后**逐行校验并预览**（标红失败行+原因），
确认后才入库。上传限制：**5MB / 5000 行**；预览数据内存暂存 30 分钟过期。

### 1.1 字段表

| 列名 | 必填 | 校验规则 | 说明 |
|---|---|---|---|
| `emby_user_id` | ✅ | 非空，≤64 字节 | Emby 用户 ID，匹配已有用户的唯一键 |
| `username` | | ≤64 字符 | 留空时新用户默认 `user-` + ID 前 8 位 |
| `expire_at` | | `2006-01-02` / `2006-01-02 15:04` / `2006-01-02 15:04:05` / RFC3339 | 留空=无到期时间 |
| `is_whitelist` | | true/false/1/0/yes/no | 白名单标记 |
| `max_stream` | | 整数 0~100 | 并发播放配额 |
| `monthly_request_quota` | | 非负整数或留空 | 自定义月度额度；**留空=跟随全局默认** |
| `monthly_request_used` | | 非负整数 | 当月已用求片数 |
| `note` | | ≤500 字符 | 备注 |
| `status` | | active/disabled/archived | 留空默认 active |
| `local_password_hash` | | bcrypt 正则 `^\$2[aby]\$\d{2}\$[./A-Za-z0-9]{53}$` | 哈希迁移分支，见 1.2 |
| `plain_password` | | 6~72 字节 | 明文迁移分支，见 1.2；**与 hash 互斥** |

### 1.2 两个密码分支（互斥，同行只能填一个）

**分支 A：`local_password_hash`（同 Emby 实例面板迁移）**
- 合法 bcrypt 哈希原样入库；不操作 Emby；不填 `encrypted_password`（唯一例外分支）；
- 不需要主密钥；用户原密码直接可登录。

**分支 B：`plain_password`（跨实例完整迁移）**
- 明文仅导入瞬时驻留内存，不裸存；
- 后端强制双存：bcrypt → `local_password_hash`；本机主密钥 AES-GCM → `encrypted_password`；
- 勾选【同步在 Emby 创建/更新用户】时：Emby 不存在该用户 → 创建 + 写入该明文密码 +
  复制模板用户全部权限策略；已存在 → 按冲突策略处理。

两列都留空：只迁移业务数据，不动密码（已有用户保留原凭证；新用户无本地密码，
可走 Emby 认证登录或管理员重置）。

### 1.3 导入选项

| 选项 | 取值 | 说明 |
|---|---|---|
| 同步在 Emby 创建/更新用户 | 勾选/不勾 | 勾选需已配置 Emby 地址、API Key、模板用户 ID；仅对含明文的行生效 |
| 冲突策略（Emby 侧用户名已存在） | `skip` / `overwrite_policy` / `reset_password` | 跳过 / 覆盖 Policy 为模板策略 / 重置密码为 CSV 明文 |
| 失败处理 | `skip` / `rollback` | 跳过失败行并记录报告（逐行事务）/ 整体回滚（含删除本次已创建的 Emby 用户） |

⚠️ **冲突策略不可回滚**：`overwrite_policy` / `reset_password` 对**已存在** Emby 用户的
Policy/密码修改在入库前执行，**不随导入回滚恢复**（预览页有明确警告，操作逐条记审计）；
本次**新建**的 Emby 用户在失败/回滚时会补偿删除，防孤儿账号。

用户名全局唯一（**不区分大小写**，唯一索引 `uq_users_username_lower`）：
入库时重名冲突的行会失败并在报告中标注原因；同步合并遇重名同样拒绝并提示先处理。

### 1.4 入库行为

- 按 `emby_user_id` 判断新增/更新；更新**不覆盖**未提供的密码字段；
- 新用户首次入库发放一次性首次赠送额度（`is_first_gifted` 保证不重复）；
- 续费台账 kind=`import`；导入批次与逐行结果存 `import_batches`/`import_results`；
- 预览与入库均记审计（`import_preview` / `import_commit`）；
- 导入报告区分：新增/更新、成功行/失败行、失败原因。

### 1.5 字段映射（外部 CSV 列名适配）

系统设置页 `csv_field_map`（JSON 对象）：**键=标准字段名，值=外部 CSV 的实际表头别名**。
例：外部表头是中文「用户ID」「到期」时配置：

```json
{"emby_user_id": "用户ID", "expire_at": "到期", "username": "用户名"}
```

匹配忽略大小写与首尾空白；别名未命中时回退按标准列名找。标准列名无需映射。

## 2. 用户导出与双高危开关

入口：用户管理页「导出」弹窗（POST `/admin/export/users`）。

默认列（11 列）：

```
emby_user_id,用户名,到期时间,是否白名单,并发配额,自定义月度求片额度,
当月已用求片数,剩余可用求片数,备注,状态,剩余天数
```

格式约定：时间 `YYYY-MM-DD HH:MM:SS`；布尔 `true/false`；
自定义额度留空显示 `跟随全局`；白名单剩余天数显示 `永不过期`；
剩余可用求片数 = 生效额度 + 赠送余额 − 当月已用。

| 开关 | 默认 | 行为 |
|---|---|---|
| 【导出本地 bcrypt 密码哈希】 | 关 | 追加 `local_password_hash` 列；弹窗风险提示；审计 `export_hash_enabled` |
| 【允许解密导出留存明文密码】 | 关 | 追加 `明文密码` 列；**红色二次确认**输入「确认解密导出」；校验主密钥可用（缺失 503 拒绝 + 审计 `export_plain_denied`）；解密失败/密文为空的单元格填 `[无法解密]`；审计 `export_plain_decrypt` |

导出的 CSV 可直接作为导入文件回灌（列名兼容），实现备份/迁移闭环。
示例见 `examples/users_export_example.csv`（默认列，不含敏感列）。

## 3. 其他导出

| 接口 | 文件名 | 列 |
|---|---|---|
| 续费/兑换台账 `GET /admin/export/renewals` | `renewals_日期.csv` | id,用户,操作人,类型,套餐天数,旧到期,新到期,卡密,备注,时间 |
| 求片记录 `GET /admin/export/requests` | `requests_日期.csv` | id,提交用户,TMDB标题,tmdb_id,类型,年份,状态,管理员备注,是否占用额度,提交时间 |
| 卡密 `GET /admin/export/cards` | `cards_日期.csv` | code,绑定天数,状态,创建人,兑换用户,兑换时间,作废原因,创建时间 |
| 卡密文本 `GET /admin/export/cards/text?codes=...` | 文本下载 | 本批生成的卡密，一行一个，便于直接发用户 |
| 审计日志 `GET /admin/export/audit` | `audit_日期.csv` | id,操作者类型,操作者,动作,对象类型,对象ID,详情,IP,时间 |

台账「类型」取值：renew/redeem/whitelist_redeem/admin_adjust/import/gift/whitelist。

## 4. 安全约定

- **公式注入防护**：任何以 `=`、`+`、`-`、`@`、Tab、CR 开头的单元格导出时加 `'` 前缀；
  前导空白（空格/Tab/换行）后隐藏公式触发字符的（如 ` =cmd`）同样加前缀，
  防 Excel 公式执行（SafeCell）；
- 导入解析剥 BOM、容忍引号异常（LazyQuotes）、不限列数（按表头映射取列）；
- 敏感列（哈希/明文）只在管理员显式开启开关时出现，全程审计；
  明文 CSV 用完立即销毁（见迁移文档）；
- 上传/导出接口均限流 + CSRF + 管理员角色校验。