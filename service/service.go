// Package service installs and runs lattice-host as a Windows service
// ("LatticeHost"). Off Windows every call returns ErrUnsupported so the rest
// of the agent still builds and tests on macOS and Linux.
package service

import (
	"context"
	"errors"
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
