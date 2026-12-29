// Package deploy 内嵌建表脚本：二进制在空目录直接运行也能完成数据库初始化，
// 不依赖源码目录中的 deploy/schema.sql 文件（零配置一键启动硬性要求）。
// 外部文件仍可通过 SCHEMA_FILE 环境变量可选覆盖（调试用）。
package deploy

import _ "embed"

// SchemaSQL 完整建表 & 初始化脚本（幂等），与 deploy/schema.sql 同源。
//
//go:embed schema.sql
var SchemaSQL string
