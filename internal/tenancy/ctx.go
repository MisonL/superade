package tenancy

import "context"

type ctxKey int

const workspaceKey ctxKey = 1

// WithWorkspace 把当前 workspace 放入 context，供 store/authz 强制过滤。
func WithWorkspace(ctx context.Context, ws string) context.Context {
	return context.WithValue(ctx, workspaceKey, ws)
}

// Workspace 读取 context 里的 workspace；缺失即报错（多租户边界不得默认放开）。
func Workspace(ctx context.Context) (string, error) {
	v, ok := ctx.Value(workspaceKey).(string)
	if !ok || v == "" {
		return "", errNoWorkspace
	}
	return v, nil
}

type multiTenantError struct{}

func (multiTenantError) Error() string { return "tenancy: missing workspace scope" }

var errNoWorkspace = multiTenantError{}
