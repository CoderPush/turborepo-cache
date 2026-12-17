package auth

import "errors"

var (
	errEmpty = errors.New("auth: token is empty")
	errSame  = errors.New("auth: main and shared tokens must differ")
)
