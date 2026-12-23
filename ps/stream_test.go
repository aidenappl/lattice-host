//go:build !windows

package ps

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A stand-in "powershell" (a shell script ignoring its args) proves lines
// stream from both stdout and stderr and the exit code becomes the error.
func TestRunFileStreams(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "pwsh")
	_ = os.WriteFile(fake, []byte("#!/bin/sh\necho one\necho two >&2\nprintf 'three\\r\\n'\nexit 3\n"), 0o755)
	var got []string
	err := PowerShell{Path: fake}.RunFile(context.Background(), "build.ps1", []string{"-X", "y"}, func(l string) { got = append(got, l) })
	if err == nil || !strings.Contains(err.Error(), "exited 3") {
		t.Errorf("err = %v", err)
	}
	if strings.Join(got, ",") != "one,two,three" {
		t.Errorf("lines = %q", got)
	}
}
