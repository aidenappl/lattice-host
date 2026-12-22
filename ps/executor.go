// Package ps runs PowerShell (and through it WMI/CIM, Hyper-V and the Windows
// Update Agent COM API). Every collector goes through Executor so tests can
// replay captured JSON with Fake instead of touching a real host.
package ps

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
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
	cmd.Stdin = strings.NewReader(StdinPayload(script))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	hideWindow(cmd)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, ErrSummary(stderr.String()))
	}
	return Decode(name, stdout.Bytes(), out)
}

// StdinPayload is the one line PowerShell reads from stdin.
//
// With "-Command -" PowerShell runs stdin line by line, as if typed at a
// prompt: a statement spread over lines (a multi-line [pscustomobject]@{ … })
// never completes, nothing is printed and the exit code is 0. That emptied
// every inventory and capacity report on real hosts (v0.0.4). So the script
// travels base64-encoded inside a single line and runs through
// Invoke-Expression; -EncodedCommand is avoided because its command line is
// capped at 32K characters. A terminating error writes to stderr and exits 1.
func StdinPayload(script string) string {
	b64 := base64.StdEncoding.EncodeToString([]byte(prelude + script))
	return "try { Invoke-Expression ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('" + b64 +
		"'))) } catch { [Console]::Error.WriteLine($_); exit 1 }\n"
}

// mayBeEmpty names the scripts whose JSON is a list that can be empty:
// ConvertTo-Json prints nothing for an empty @(). Every other script ends by
// printing an object, so no output means it did not run (see StdinPayload).
var mayBeEmpty = map[string]bool{
	"vm_find":        true, // no VM carries the marker
	"updates_search": true, // nothing to install
	"vms_running":    true, // no managed VM is running
}

// MayBeEmpty reports whether a script may legitimately print nothing.
func MayBeEmpty(name string) bool { return mayBeEmpty[name] }

// Decode parses a script's output. Empty output leaves out untouched for the
// scripts MayBeEmpty allows and is an error for every other one.
func Decode(name string, b []byte, out any) error {
	b = bytes.TrimSpace(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")))
	if len(b) == 0 {
		if MayBeEmpty(name) {
			return nil
		}
		return fmt.Errorf("%s: powershell printed nothing", name)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s: decode: %w", name, err)
	}
	return nil
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// ErrSummary is the part of PowerShell's stderr worth logging: up to three
// meaningful lines joined with " | ". PowerShell puts the position first
// ("At line:9 char:29"), echoes the source on "+ " lines and only then says
// what is wrong ("The Try statement is missing its Catch or Finally block"),
// so keeping just the first line lost the message. Echo lines and
// "CategoryInfo"/"FullyQualifiedErrorId" trailers are dropped, colour codes
// stripped, and the result capped at 600 bytes.
func ErrSummary(stderr string) string {
	var keep []string
	for _, l := range strings.Split(ansi.ReplaceAllString(stderr, ""), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "+") {
			continue
		}
		keep = append(keep, l)
		if len(keep) == 3 {
			break
		}
	}
	s := strings.Join(keep, " | ")
	if len(s) > 600 {
		s = s[:600]
	}
	return s
}

// WithParams prepends "$p = <params>" to a script. The parameters travel
// as base64 JSON, so no value an API sends can become PowerShell source.
func WithParams(script string, params any) string {
	b, err := json.Marshal(params)
	if err != nil {
		b = []byte("{}")
	}
	return "$p = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('" +
		base64.StdEncoding.EncodeToString(b) + "')) | ConvertFrom-Json;\n" + script
}

// ParamsOf decodes the parameters WithParams embedded (for tests).
func ParamsOf(script string, out any) error {
	const pre = "FromBase64String('"
	i := strings.Index(script, pre)
	if i < 0 {
		return fmt.Errorf("no params")
	}
	rest := script[i+len(pre):]
	j := strings.IndexByte(rest, '\'')
	b, err := base64.StdEncoding.DecodeString(rest[:j])
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// Fake replays canned output by script name. Calls records every name run
// and Scripts the matching script text. Handler, when set, answers first
// (return ok=false to fall through to Outputs).
type Fake struct {
	Outputs map[string]string
	Errors  map[string]error
	Calls   []string
	Scripts []string
	Handler func(name, script string) (out string, err error, ok bool)
	mu      sync.Mutex
}

func (f *Fake) JSON(_ context.Context, name, script string, out any) error {
	f.mu.Lock()
	f.Calls = append(f.Calls, name)
	f.Scripts = append(f.Scripts, script)
	h := f.Handler
	f.mu.Unlock()
	if h != nil {
		if s, err, ok := h(name, script); ok {
			if err != nil {
				return err
			}
			return Decode(name, []byte(s), out)
		}
	}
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
