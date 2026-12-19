package db

import (
	"errors"
	"fmt"
)

// ValidationError 表示请求参数或业务规则校验不通过。
// API 层可把它的文案作为 4xx 响应直接返回给用户；其它错误（SQLite 故障等）
// 一律记录日志并返回通用 500 文案。
type ValidationError struct{ msg string }

func (e *ValidationError) Error() string { return e.msg }

// validationf 构造一条面向用户的业务校验错误，文案应为中文。
func validationf(format string, args ...interface{}) error {
	return &ValidationError{msg: fmt.Sprintf(format, args...)}
}

// IsValidation reports whether err is a user-facing validation error.
func IsValidation(err error) bool {
	var v *ValidationError
	return errors.As(err, &v)
}
