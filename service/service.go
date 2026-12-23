// Package service installs and runs lattice-host as a Windows service
// ("LatticeHost"). Off Windows every call returns ErrUnsupported so the rest
// of the agent still builds and tests on macOS and Linux.
package service

import (
	"context"
	"errors"
	"strings"
)

// Name is the service name; DisplayName what services.msc shows.
const (
	Name        = "LatticeHost"
	DisplayName = "Lattice Host Agent"
	Description = "Reports this Hyper-V host's health, capacity and updates to Lattice (read-only unless host.yaml allows writes)."
)

// ErrUnsupported is returned off Windows.
var ErrUnsupported = errors.New("service: only available on Windows")

// InstallOptions are the service install flags.
type InstallOptions struct {
	// Account runs the service, e.g. ".\lattice-host" or "DOMAIN\svc-lattice".
	// Empty uses NT SERVICE\LatticeHost (a virtual account), which still
	// needs Hyper-V Administrators and Performance Monitor Users.
	Account  string
	Password string
	NoStart  bool
}

// RunFunc is the agent's main loop; it returns when ctx ends.
type RunFunc func(ctx context.Context) error

// ExeOf is the executable of a service command line ("C:\x y\a.exe" run).
func ExeOf(cmdline string) string {
	cmdline = strings.TrimSpace(cmdline)
	if strings.HasPrefix(cmdline, `"`) {
		if i := strings.Index(cmdline[1:], `"`); i >= 0 {
			return cmdline[1 : i+1]
		}
		return strings.Trim(cmdline, `"`)
	}
	if i := strings.IndexByte(cmdline, ' '); i >= 0 {
		return cmdline[:i]
	}
	return cmdline
}
