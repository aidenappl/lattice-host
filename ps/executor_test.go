package ps

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestListAcceptsObjectArrayAndNothing(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{`{"l":{"a":1}}`, 1},
		{`{"l":[{"a":1},{"a":2}]}`, 2},
		{`{"l":null}`, 0},
		{`{}`, 0},
	} {
		var v struct {
			L List[struct{ A int }] `json:"l"`
		}
		if err := Decode("t", []byte(tc.in), &v); err != nil || len(v.L) != tc.want {
			t.Errorf("%s: len %d err %v", tc.in, len(v.L), err)
		}
	}
}

func TestDecodeStripsBOM(t *testing.T) {
	var v map[string]int
	if err := Decode("t", []byte("\xef\xbb\xbf{\"a\":1}\r\n"), &v); err != nil || v["a"] != 1 {
		t.Fatalf("BOM: %v %v", v, err)
	}
}

// Empty output used to decode as "found nothing", which hid scripts that
// never ran. Only list scripts may print nothing.
func TestDecodeEmptyIsAnErrorUnlessAllowed(t *testing.T) {
	for _, name := range []string{"inventory", "capacity", "health", "updates", "licence_read", "vm_new", "host_reboot"} {
		var v map[string]any
		if err := Decode(name, []byte("  \r\n"), &v); err == nil {
			t.Errorf("%s: empty output decoded without an error", name)
		}
	}
	for _, name := range []string{"vm_find", "updates_search", "vms_running"} {
		var v List[int]
		if err := Decode(name, nil, &v); err != nil || v != nil {
			t.Errorf("%s: %v %v", name, v, err)
		}
	}
}

func TestStdinPayloadIsOneLine(t *testing.T) {
	script := "[pscustomobject]@{\n  a = 1\n  b = 'x'\n} | ConvertTo-Json -Compress\n"
	got := StdinPayload(script)
	if strings.Count(got, "\n") != 1 || !strings.HasSuffix(got, "\n") {
		t.Fatalf("payload must be exactly one line, got %q", got)
	}
	if strings.Contains(got, "pscustomobject") {
		t.Fatal("script source must travel encoded, not as PowerShell lines")
	}
	i := strings.Index(got, "FromBase64String('")
	j := strings.Index(got[i+18:], "'")
	dec, err := base64.StdEncoding.DecodeString(got[i+18 : i+18+j])
	if err != nil || string(dec) != prelude+script {
		t.Fatalf("payload does not decode to prelude+script: %q %v", dec, err)
	}
	if !strings.Contains(got, "catch { [Console]::Error.WriteLine($_); exit 1 }") {
		t.Fatal("a terminating error must exit non-zero")
	}
}

// fakePowerShell re-runs this test binary as "powershell.exe": it records
// stdin and answers as told by LATTICE_PS_FAKE.
func TestHelperPowerShell(t *testing.T) {
	mode := os.Getenv("LATTICE_PS_FAKE")
	if mode == "" {
		return
	}
	in, _ := io.ReadAll(os.Stdin)
	_ = os.WriteFile(os.Getenv("LATTICE_PS_STDIN"), in, 0o600)
	switch mode {
	case "json":
		fmt.Print(`{"a":1}`)
	case "fail":
		fmt.Fprint(os.Stderr, "Get-CimInstance : Access denied\n")
		os.Exit(1)
	}
	os.Exit(0)
}

func fakePowerShell(t *testing.T, mode string) (PowerShell, string) {
	t.Helper()
	dir := t.TempDir()
	stdin := filepath.Join(dir, "stdin")
	wrapper := filepath.Join(dir, "powershell")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\nLATTICE_PS_FAKE=" + mode + " LATTICE_PS_STDIN=" + stdin + " exec " + exe + " -test.run=TestHelperPowerShell\n"
	if err := os.WriteFile(wrapper, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return PowerShell{Path: wrapper}, stdin
}

func TestPowerShellSendsOneLineAndFailsOnEmpty(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a sh wrapper; TestRealPowerShell covers Windows")
	}
	script := "[pscustomobject]@{\n  a = 1\n} | ConvertTo-Json\n"

	p, stdin := fakePowerShell(t, "json")
	var v map[string]int
	if err := p.JSON(context.Background(), "inventory", script, &v); err != nil || v["a"] != 1 {
		t.Fatalf("json: %v %v", v, err)
	}
	sent, _ := os.ReadFile(stdin)
	if strings.Count(string(sent), "\n") != 1 {
		t.Fatalf("stdin had %d lines, want 1: %q", strings.Count(string(sent), "\n"), sent)
	}

	p, _ = fakePowerShell(t, "empty")
	if err := p.JSON(context.Background(), "inventory", script, &v); err == nil {
		t.Fatal("empty stdout with exit 0 must be an error for inventory")
	}
	if err := p.JSON(context.Background(), "vm_find", script, &v); err != nil {
		t.Fatalf("vm_find may print nothing: %v", err)
	}

	p, _ = fakePowerShell(t, "fail")
	err := p.JSON(context.Background(), "inventory", script, &v)
	if err == nil || !strings.Contains(err.Error(), "Access denied") {
		t.Fatalf("want the stderr line in the error, got %v", err)
	}
}

func TestFake(t *testing.T) {
	f := &Fake{Outputs: map[string]string{"x": `[1,2]`}}
	var got List[int]
	if err := f.JSON(context.Background(), "x", "", &got); err != nil || len(got) != 2 {
		t.Fatal(got, err)
	}
	if err := f.JSON(context.Background(), "missing", "", &got); err == nil {
		t.Fatal("want error for a script with no fixture")
	}
	if len(f.Calls) != 2 {
		t.Fatal(f.Calls)
	}
}

func TestWithParamsRoundTrip(t *testing.T) {
	in := map[string]any{"name": "x'; Remove-Item C:\\ -Recurse #", "n": 3.0}
	s := WithParams("Get-VM", in)
	if strings.Contains(s, "Remove-Item") {
		t.Fatal("a parameter value reached the script source")
	}
	var out map[string]any
	if err := ParamsOf(s, &out); err != nil || out["name"] != in["name"] || out["n"] != 3.0 {
		t.Fatalf("%v %v", out, err)
	}
}

func TestErrSummaryKeepsTheMessage(t *testing.T) {
	// What powershell.exe 5.1 wrote for the v0.0.5 inventory.
	stderr := "At line:9 char:29\r\n+ $vmhost = Try { Get-VMHost }\r\n+                             ~\r\n" +
		"The Try statement is missing its Catch or Finally block.\r\n" +
		"    + CategoryInfo          : ParserError: (:) [], ParseException\r\n" +
		"    + FullyQualifiedErrorId : MissingCatchOrFinally\r\n"
	got := ErrSummary(stderr)
	want := "At line:9 char:29 | The Try statement is missing its Catch or Finally block."
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := ErrSummary("\x1b[31;1mGet-Item: \x1b[31;1mCannot find drive.\x1b[0m\n"); got != "Get-Item: Cannot find drive." {
		t.Fatalf("ansi: %q", got)
	}
	if got := ErrSummary("a\nb\nc\nd\n"); got != "a | b | c" {
		t.Fatalf("three lines: %q", got)
	}
}
