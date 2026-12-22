//go:build windows

package console

import (
	"io"
	"os"
)

// openPipe connects to the VM's COM1 pipe as a client.
func openPipe(id int64) (io.ReadCloser, error) {
	return os.OpenFile(PipePath(id), os.O_RDWR, 0)
}
