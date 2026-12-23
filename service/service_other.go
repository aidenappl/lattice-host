//go:build !windows

package service

func Install(string, InstallOptions) error { return ErrUnsupported }
func Uninstall() error                     { return ErrUnsupported }
func Start() error                         { return ErrUnsupported }
func Stop() error                          { return ErrUnsupported }
func RestartArmed() error                  { return ErrUnsupported }
func Config() (string, string, error)      { return "", "", ErrUnsupported }

// IsService is always false off Windows.
func IsService() bool { return false }

// Run is never reached off Windows (IsService is false).
func Run(RunFunc) error { return ErrUnsupported }
