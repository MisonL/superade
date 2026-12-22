// Package migrations 内嵌 SQL 迁移文件，供 store 层执行器使用（无外部依赖）。
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS

// Dir 返回内嵌文件系统。
func Dir() embed.FS { return FS }
