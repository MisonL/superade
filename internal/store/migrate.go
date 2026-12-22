package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

// Migrate 执行内嵌迁移。driver 由调用方注册（如 pgx）；此处仅依赖 database/sql，
// 使骨架在无 driver 时也能编译。
func Migrate(ctx context.Context, db *sql.DB, fsys fs.FS, dir string, up bool) error {
	if db == nil {
		return errors.New("store: nil db")
	}
	suffix := ".down.sql"
	if up {
		suffix = ".up.sql"
	}
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return err
	}
	var files []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), suffix) {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	if !up {
		sort.Sort(sort.Reverse(sort.StringSlice(files)))
	}
	for _, name := range files {
		b, err := fs.ReadFile(fsys, dir+"/"+name)
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, string(b)); err != nil {
			return fmt.Errorf("store: apply %s: %w", name, err)
		}
	}
	return nil
}

// Files 返回内嵌的迁移文件名（供 CLI 展示与测试）。
func Files(fsys fs.FS, dir string) ([]string, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}
