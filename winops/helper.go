package winops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/aidenappl/lattice-host/collectors"
	"github.com/aidenappl/lattice-host/maint"
	"github.com/aidenappl/lattice-host/ps"
)

// The SYSTEM helper's actions (maint.Serve). Exactly these, nothing else.
const (
	ActionUpdatesSearch  = "updates_search"
	ActionUpdatesInstall = "updates_install"
	ActionLicenceRearm   = "licence_rearm"
	ActionHostReboot     = "host_reboot"
)

// host_reboot limits.
const (
	DefaultRebootDelay = 30
	MinRebootDelay     = 30
	MaxRebootDelay     = 600
	MaxReasonLen       = 200
	// MaxInstallIDs bounds one updates_install.
	MaxInstallIDs = 200
)

// InstallParams are updates_install's helper params: update ids (GUIDs)
// the search returned, or KB numbers.
type InstallParams struct {
	IDs []string `json:"ids"`
}

// RebootParams are host_reboot's helper params.
type RebootParams struct {
	Reason string `json:"reason"`
	DelayS int    `json:"delay_s"`
}

var (
	reUpdateGUID = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)
	reKB         = regexp.MustCompile(`^KB[0-9]{4,8}$`)
)

// CheckUpdateIDs validates update ids: each a WUA update id (GUID) or a KB
// number (KB5048654), at most MaxInstallIDs, no duplicates. needOne refuses
// an empty list.
func CheckUpdateIDs(ids []string, needOne bool) error {
	if needOne && len(ids) == 0 {
		return errors.New("ids is required")
	}
	if len(ids) > MaxInstallIDs {
		return fmt.Errorf("at most %d ids", MaxInstallIDs)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !reUpdateGUID.MatchString(id) && !reKB.MatchString(id) {
			return fmt.Errorf("bad update id %q (want an update GUID or KB<number>)", id)
		}
		k := strings.ToLower(id)
		if seen[k] {
			return fmt.Errorf("duplicate update id %q", id)
		}
		seen[k] = true
	}
	return nil
}

// SanitizeReason makes a reboot reason safe to pass to shutdown.exe /c:
// one line of printable ASCII (anything else becomes "?", line breaks and
// tabs a space), double quotes turned into single ones (Windows PowerShell
// 5.1 does not escape them for native commands), trimmed, at most
// MaxReasonLen characters.
func SanitizeReason(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteByte('\'')
		case r == '\r' || r == '\n' || r == '\t':
			b.WriteByte(' ')
		case r >= 0x20 && r <= 0x7e:
			b.WriteRune(r)
		default:
			b.WriteByte('?')
		}
	}
	out := strings.TrimSpace(b.String())
	if len(out) > MaxReasonLen {
		out = strings.TrimSpace(out[:MaxReasonLen])
	}
	return out
}

func noParams(raw json.RawMessage) (any, error) {
	var p struct{}
	if err := maint.Strict(raw, &p); err != nil {
		return nil, err
	}
	return nil, nil
}

func runJSON(ctx context.Context, exec ps.Executor, name, script string) (json.RawMessage, error) {
	var out json.RawMessage
	if err := exec.JSON(ctx, name, script, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// HelperActions is the helper's fixed action table. It is also what an
// elevated agent runs in-process (maint.Local), so both paths validate and
// run exactly the same way. No action takes a path, a command or a script.
func HelperActions() map[string]maint.Action {
	return map[string]maint.Action{
		// Read-only: the Windows Update search for host_updates and for
		// updates_install's search step.
		ActionUpdatesSearch: {
			Timeout:  20 * time.Minute,
			Validate: noParams,
			Run: func(ctx context.Context, exec ps.Executor, _ any) (json.RawMessage, error) {
				return runJSON(ctx, exec, ActionUpdatesSearch, collectors.UpdatesSearchScript)
			},
		},
		ActionUpdatesInstall: {
			Timeout: 3 * time.Hour,
			Validate: func(raw json.RawMessage) (any, error) {
				var p InstallParams
				if err := maint.Strict(raw, &p); err != nil {
					return nil, err
				}
				if err := CheckUpdateIDs(p.IDs, true); err != nil {
					return nil, err
				}
				return p, nil
			},
			Run: func(ctx context.Context, exec ps.Executor, p any) (json.RawMessage, error) {
				return runJSON(ctx, exec, ActionUpdatesInstall, ps.WithParams(scriptInstall, map[string]any{"ids": p.(InstallParams).IDs}))
			},
		},
		// Re-checks the licence itself: a request can't rearm a non-eval
		// edition or one with no rearms left.
		ActionLicenceRearm: {
			Timeout:  10 * time.Minute,
			Validate: noParams,
			Run: func(ctx context.Context, exec ps.Executor, _ any) (json.RawMessage, error) {
				var lic licence
				if err := exec.JSON(ctx, "licence_read", scriptLicence, &lic); err != nil {
					return nil, err
				}
				if err := lic.rearmable(); err != nil {
					return nil, &maint.RefusedError{Reason: err.Error()}
				}
				return runJSON(ctx, exec, ActionLicenceRearm, scriptRearm)
			},
		},
		ActionHostReboot: {
			Timeout: 5 * time.Minute,
			Validate: func(raw json.RawMessage) (any, error) {
				var p RebootParams
				if err := maint.Strict(raw, &p); err != nil {
					return nil, err
				}
				if p.Reason == "" || p.Reason != SanitizeReason(p.Reason) {
					return nil, fmt.Errorf("reason must be 1-%d printable ASCII characters without double quotes", MaxReasonLen)
				}
				if p.DelayS < MinRebootDelay || p.DelayS > MaxRebootDelay {
					return nil, fmt.Errorf("delay_s must be %d-%d", MinRebootDelay, MaxRebootDelay)
				}
				return p, nil
			},
			Run: func(ctx context.Context, exec ps.Executor, p any) (json.RawMessage, error) {
				r := p.(RebootParams)
				return runJSON(ctx, exec, ActionHostReboot, ps.WithParams(scriptReboot, map[string]any{"delay_s": r.DelayS, "reason": "Lattice: " + r.Reason}))
			},
		},
	}
}
