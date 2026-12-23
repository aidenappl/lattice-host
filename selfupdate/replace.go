package selfupdate

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aidenappl/lattice-host/protocol"
)

// ReplaceWithRelease replaces exe, whose version is running, with release
// version: downloaded by Fetch (checked against the release's own .sha256),
// then required to print exactly version, then swapped in (the old file is
// kept as exe+".old"). It is the SYSTEM maintenance helper updating its own
// protected copy (APL-931); the request only picks which genuine release,
// and downgrades are refused. It returns false when exe already is version.
func ReplaceWithRelease(ctx context.Context, hc *http.Client, baseURL, exe, running, version string,
	runVersion func(ctx context.Context, path string) (string, error)) (bool, error) {
	if !ValidVersion(version) {
		return false, &FetchError{Code: protocol.ErrBadRequest, Msg: fmt.Sprintf("version %q is not vX.Y.Z", version)}
	}
	switch Decide(running, version, false) {
	case PlanNoop:
		return false, nil
	case PlanRefuseDowngrade:
		return false, &FetchError{Code: ErrDowngrade, Msg: fmt.Sprintf("%s is older than %s", version, running)}
	}
	staged := strings.TrimSuffix(exe, ".exe") + ".new.exe"
	defer os.Remove(staged) // gone after a swap
	if err := Fetch(ctx, hc, baseURL, version, staged); err != nil {
		return false, err
	}
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	v, err := runVersion(vctx, staged)
	cancel()
	if err != nil || v != version {
		return false, &FetchError{Code: ErrVersionMismatch, Msg: fmt.Sprintf("the new binary reports %q (%v), want %s", v, err, version)}
	}
	if err := swap(exe, staged, exe+".old"); err != nil {
		return false, &FetchError{Code: ErrSwap, Msg: err.Error()}
	}
	return true, nil
}
