//go:build windows

package ps

import (
	"context"
	"strings"
	"testing"
)

// TestRealPowerShell runs a multi-line [pscustomobject]@{} through
// powershell.exe the way collectors do. Under the old "-Command -" stdin
// handling this printed nothing (APL-927).
func TestRealPowerShell(t *testing.T) {
	var v struct {
		A int    `json:"a"`
		B string `json:"b"`
	}
	script := "[pscustomobject]@{\n  a = 1\n  b = 'x'\n} | ConvertTo-Json -Compress\n"
	if err := (PowerShell{}).JSON(context.Background(), "inventory", script, &v); err != nil || v.A != 1 || v.B != "x" {
		t.Fatalf("got %+v, %v", v, err)
	}
	err := (PowerShell{}).JSON(context.Background(), "inventory", "Get-Item 'C:\\no\\such\\path'\n", &v)
	if err == nil || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("a terminating error must fail with exit 1, got %v", err)
	}
}
