//go:build !unix

package switchover

import (
	"context"
	"errors"
	"time"
)

func QuiescePIDFile(string) error { return errors.New("writer handoff signals require POSIX") }

func StopPIDFile(context.Context, string, time.Duration) error {
	return errors.New("process stop signals require POSIX")
}
