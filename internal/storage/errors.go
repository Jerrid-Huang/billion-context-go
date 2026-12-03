package storage

import "errors"

var (
	ErrClosed          = errors.New("storage: store is closed")
	ErrInvalidArgument = errors.New("storage: invalid argument")
)
