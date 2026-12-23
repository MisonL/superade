package service

import (
	"errors"
	"fmt"
	"net/http"
)

// Error 是领域错误，handler 直接映射成 SPEC-P1-03 §0 的
// {"error":{"code","message","details"}} 响应。
type Error struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func newError(status int, code, msg string) *Error {
	return &Error{Status: status, Code: code, Message: msg}
}

func (e *Error) withDetails(kv ...any) *Error {
	d := make(map[string]any, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		k, ok := kv[i].(string)
		if !ok {
			continue
		}
		d[k] = kv[i+1]
	}
	e.Details = d
	return e
}

// 常用错误构造器；code 与 SPEC-P1-03 的错误码约定一致。
func errInvalid(code, msg string) *Error { return newError(http.StatusBadRequest, code, msg) }
func errUnauthenticated() *Error {
	return newError(http.StatusUnauthorized, "unauthenticated", "缺少或无效的身份凭据")
}
func errForbidden(code, msg string) *Error { return newError(http.StatusForbidden, code, msg) }
func errNotFound(obj, id string) *Error {
	return newError(http.StatusNotFound, "not_found", obj+" 不存在").withDetails("id", id)
}
func errConflict(code, msg string) *Error { return newError(http.StatusConflict, code, msg) }

// IllegalTransition 把 domain.GuardErr 映射成 409：非法跳步与守卫失败都是冲突语义。
func illegalTransition(from, to, code, msg string) *Error {
	return errConflict(code, "非法迁移 "+from+" -> "+to+": "+msg).
		withDetails("from", from, "to", to)
}

// AsError 把任意 error 归一成 *Error（未知错误按 500 处理，不吞掉原始信息）。
func AsError(err error) *Error {
	var se *Error
	if errors.As(err, &se) {
		return se
	}
	return newError(http.StatusInternalServerError, "internal", fmt.Sprintf("内部错误: %v", err))
}

// NewInvalid / NewUnauthenticated / NewInternal 是给传输层（handler、identity resolver）
// 用的导出构造器，保证错误契约只有一种形状。
func NewInvalid(code, msg string) *Error { return newError(http.StatusBadRequest, code, msg) }

func NewUnauthenticated(code, msg string) *Error { return newError(http.StatusUnauthorized, code, msg) }

func NewInternal(code, msg string) *Error { return newError(http.StatusInternalServerError, code, msg) }

func NewForbidden(code, msg string) *Error { return newError(http.StatusForbidden, code, msg) }
