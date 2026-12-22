// Package ps runs PowerShell (and through it WMI/CIM, Hyper-V and the Windows
// Update Agent COM API). Every collector goes through Executor so tests can
// replay captured JSON with Fake instead of touching a real host.
package ps

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Executor runs a read-only PowerShell script that writes one JSON document
// to stdout, and decodes it into out.
type Executor interface {
	JSON(ctx context.Context, name, script string, out any) error
}

// PowerShell is the real executor: Windows PowerShell 5.1, no profile, no
// prompts. A script must end by piping its result to ConvertTo-Json.
type PowerShell struct {
	// Path defaults to powershell.exe.
	Path    string
	Timeout time.Duration
}

// prelude makes non-terminating errors terminate and keeps progress bars
// (which PowerShell writes as CLIXML to stderr) out of the output.
const prelude = "$ErrorActionPreference='Stop';$ProgressPreference='SilentlyContinue';" +
	"[Console]::OutputEncoding=[Text.Encoding]::UTF8;"

func (p PowerShell) JSON(ctx context.Context, name, script string, out any) error {
	timeout := p.Timeout
	if timeout == 0 {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	path := p.Path
	if path == "" {
		path = "powershell.exe"
	}
	cmd := exec.CommandContext(ctx, path, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", "-")
	cmd.Stdin = strings.NewReader(prelude + script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	hideWindow(cmd)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, firstLine(stderr.String()))
	}
	return Decode(name, stdout.Bytes(), out)
}

// Decode parses a script's output. Empty output (a script that found nothing)
// leaves out untouched.
func Decode(name string, b []byte, out any) error {
	b = bytes.TrimSpace(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")))
	if len(b) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s: decode: %w", name, err)
	}
	return nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// Fake replays canned output by script name. Calls records every name run.
type Fake struct {
	Outputs map[string]string
	Errors  map[string]error
	Calls   []string
}

func (f *Fake) JSON(_ context.Context, name, _ string, out any) error {
	f.Calls = append(f.Calls, name)
	if err := f.Errors[name]; err != nil {
		return err
	}
	s, ok := f.Outputs[name]
	if !ok {
		return fmt.Errorf("%s: no fake output", name)
	}
	return Decode(name, []byte(s), out)
}

// List decodes PowerShell's ConvertTo-Json quirk: one item comes out as an
// object, several as an array, none as nothing.
type List[T any] []T

func (l *List[T]) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		*l = nil
		return nil
	}
	if b[0] == '[' {
		var s []T
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*l = s
		return nil
	}
	var one T
	if err := json.Unmarshal(b, &one); err != nil {
		return err
	}
	*l = List[T]{one}
	return nil
}
