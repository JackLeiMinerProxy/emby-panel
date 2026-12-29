// Package web 嵌入全部模板与静态资源（单二进制部署，无需外部文件）。
package web

import "embed"

//go:embed templates static
var FS embed.FS
