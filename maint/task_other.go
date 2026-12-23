//go:build !windows

package maint

import (
	"context"
	"errors"
)

var errUnsupported = errors.New("maint: only available on Windows")

// Elevated is false off Windows: there is no helper to use either, so
// actions run in-process (and fail, as every PowerShell call does here).
func Elevated() bool { return false }

func TaskExists() bool { return false }

func StartTask(context.Context) error { return errUnsupported }

func AccountSID(account, serviceName string) (string, error) {
	if account == "" {
		return ServiceSID(serviceName), nil
	}
	if IsLocalSystem(account) {
		return SystemSID, nil
	}
	return "", errUnsupported
}

func PrepareDir(string, string) error { return errUnsupported }

// HelperDir is empty off Windows (there is no helper).
func HelperDir() string { return "" }

func HelperExe() string { return "" }

func VerifyHelper(string, string) error { return errUnsupported }

func InstallTask(string, string, string, string) (string, error) { return "", errUnsupported }

func UninstallTask() error { return errUnsupported }
