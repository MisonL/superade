package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Beginner 是执行迁移所需的最小能力：开启事务。
// *pgx.Conn、*pgxpool.Pool 与 pgx.Tx 都满足。
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Migrate 按文件名顺序执行内嵌迁移（up 正序、down 逆序）。
// 每个迁移文件在独立事务中执行，失败即整文件回滚；pgx 在无参数时走 simple protocol，
// 因而单个文件内的多条语句可以一次执行。
func Migrate(ctx context.Context, db Beginner, fsys fs.FS, dir string, up bool) error {
	if db == nil {
		return errors.New("store: nil db")
	}
	files, err := Files(fsys, dir)
	if err != nil {
		return err
	}
	var selected []string
	suffix := ".down.sql"
	if up {
		suffix = ".up.sql"
	}
	for _, name := range files {
		if strings.HasSuffix(name, suffix) {
			selected = append(selected, name)
		}
	}
	if !up {
		sort.Sort(sort.Reverse(sort.StringSlice(selected)))
	}
	for _, name := range selected {
		b, err := fs.ReadFile(fsys, path.Join(dir, name))
		if err != nil {
			return err
		}
		if err := applyFile(ctx, db, name, string(b)); err != nil {
			return err
		}
	}
	return nil
}

func applyFile(ctx context.Context, db Beginner, name, sql string) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin %s: %w", name, err)
	}
	if _, err := tx.Exec(ctx, sql); err != nil {
		_ = tx.Rollback(ctx)
		return fmt.Errorf("store: apply %s: %w", name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit %s: %w", name, err)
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
