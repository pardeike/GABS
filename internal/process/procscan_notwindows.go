//go:build !windows

package process

import (
	"context"
	"errors"
)

func findWindowsProcessesByName(context.Context, string) ([]int, error) {
	return nil, errors.ErrUnsupported
}
