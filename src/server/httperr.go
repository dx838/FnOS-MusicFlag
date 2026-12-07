package server

import "fmt"

// APIError 标记「用户可见」错误：writeJSON 会按 Status 与 Message 原样返回
// {"error": msg}；未标记的错误一律视为内部错误，只记日志并返回通用提示，
// 避免把 SQL、绝对路径等内部信息透给前端。
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return e.Message }

// ErrUser 构造用户可见错误。
func ErrUser(status int, format string, args ...any) error {
	return &APIError{Status: status, Message: fmt.Sprintf(format, args...)}
}
