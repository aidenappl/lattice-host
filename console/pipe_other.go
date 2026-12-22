//go:build !windows

package console

import (
	"errors"
	"io"
)

func openPipe(int64) (io.ReadCloser, error) {
	return nil, errors.New("console: named pipes are only available on Windows")
}
