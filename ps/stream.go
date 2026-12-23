package ps

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// FileRunner runs a .ps1 file and hands every output line (stdout and
// stderr, merged) to onLine as it is printed. Long jobs (image_build) use it
// instead of JSON: they report progress while they run.
type FileRunner interface {
	RunFile(ctx context.Context, path string, args []string, onLine func(string)) error
}

// RunFile runs "powershell.exe -File path args..." with p.Timeout (default
// 60 min). A non-zero exit is an error carrying the exit code.
func (p PowerShell) RunFile(ctx context.Context, path string, args []string, onLine func(string)) error {
	timeout := p.Timeout
	if timeout == 0 {
		timeout = 60 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	exe := p.Path
	if exe == "" {
		exe = "powershell.exe"
	}
	cmd := exec.CommandContext(ctx, exe, append([]string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path}, args...)...)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			onLine(strings.TrimRight(sc.Text(), "\r"))
		}
		_, _ = io.Copy(io.Discard, pr) // an over-long line must not block the child
	}()
	err := cmd.Wait()
	_ = pw.Close()
	wg.Wait()
	if ctx.Err() != nil {
		return fmt.Errorf("%s: %w", path, ctx.Err())
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return fmt.Errorf("%s exited %d", path, ee.ExitCode())
	}
	return err
}
