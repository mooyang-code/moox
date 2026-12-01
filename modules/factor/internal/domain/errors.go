package domain

import (
	"errors"
	"fmt"
)

// ErrInvalid 表示请求参数或业务输入本身不合法（例如写入方不符、期次未对齐、表达式不合法），RPC 层应映射为 INVALID_PARAM。
var ErrInvalid = errors.New("invalid argument")

type invalidError struct{ err error }

func (e invalidError) Error() string { return e.err.Error() }
func (e invalidError) Unwrap() error { return e.err }
func (e invalidError) Is(target error) bool {
	return target == ErrInvalid
}

// Invalid 给错误打上 ErrInvalid 标记而不改变原始错误文案。
func Invalid(err error) error {
	if err == nil || errors.Is(err, ErrInvalid) {
		return err
	}
	return invalidError{err: err}
}

// Invalidf 构造带 ErrInvalid 标记的格式化错误。
func Invalidf(format string, args ...any) error {
	return invalidError{err: fmt.Errorf(format, args...)}
}
