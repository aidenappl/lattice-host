// Package selfupdate is host_update (module agent.update, APL-1024): the
// agent replaces its own binary with a published release, restarts through
// the service control manager, and rolls itself back when the new binary
// does not come up.
//
// The restart mechanism is SCM recovery, not a detached helper: after the
// swap the process exits abruptly, which the SCM counts as a failure and
// answers with the service's restart recovery action (set by `service
// install`), starting the new binary from the same path. The new binary
// finds the pending-update marker first thing at start and watches itself:
// connected within 5 minutes of the swap means success (reported from the
// new process); a third start (two crashes) or the deadline means it puts
// the old binary back and exits so the SCM restarts that one, which then
// reports the update failed.
package selfupdate

import (
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// Deadline is how long the new binary has, from the swap, to reach
// `connected`; MaxStarts is how many times it may start (the third start
// after two crashes rolls back).
const (
	Deadline  = 5 * time.Minute
	MaxStarts = 2
)

var reVersion = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)

// ValidVersion reports whether v is a release tag vX.Y.Z.
func ValidVersion(v string) bool { return reVersion.MatchString(v) }

// compare returns -1, 0 or 1 for a < b, a == b, a > b; ok is false when
// either is not a release tag (a "dev" build).
func compare(a, b string) (int, bool) {
	ma, mb := reVersion.FindStringSubmatch(a), reVersion.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return 0, false
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(ma[i])
		y, _ := strconv.Atoi(mb[i])
		if x != y {
			if x < y {
				return -1, true
			}
			return 1, true
		}
	}
	return 0, true
}

// Plan is what an update request means for the running version.
type Plan int

const (
	PlanUpgrade Plan = iota
	PlanNoop
	PlanRefuseDowngrade
)

// Decide plans an update from running to target. A running build that is
// not a release tag (dev) may update to anything.
func Decide(running, target string, allowDowngrade bool) Plan {
	c, ok := compare(target, running)
	switch {
	case !ok:
		return PlanUpgrade
	case c == 0:
		return PlanNoop
	case c < 0 && !allowDowngrade:
		return PlanRefuseDowngrade
	}
	return PlanUpgrade
}

// Marker states.
const (
	StatePending    = "pending"
	StateRolledBack = "rolled_back"
)

// Marker is update-pending.json in the agent dir: written by the old
// process before the swap, read by whichever binary starts next.
type Marker struct {
	JobID     string    `json:"job_id"`
	CommandID string    `json:"command_id,omitempty"`
	RequestID string    `json:"request_id,omitempty"`
	TraceID   string    `json:"trace_id,omitempty"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	SwappedAt time.Time `json:"swapped_at"`
	Starts    int       `json:"starts"`
	State     string    `json:"state"`
	Reason    string    `json:"reason,omitempty"`
}

// Action is what a starting binary does about the marker.
type Action int

const (
	ActNone              Action = iota
	ActWatch                    // the new binary: wait for connected until the deadline
	ActRollback                 // the new binary: put the old one back and restart
	ActReportRolledBack         // the old binary after a rollback: report failed
	ActReportInterrupted        // the old binary still running after a pending swap
	ActClear                    // a marker about some other version: drop it
)

// OnStart decides, for the binary running version at now, what to do with
// m. It returns the marker to save (Starts counted) and, for ActRollback,
// the reason.
func OnStart(m *Marker, running string, now time.Time) (Action, Marker, string) {
	if m == nil {
		return ActNone, Marker{}, ""
	}
	out := *m
	switch {
	case m.State == StatePending && running == m.To:
		out.Starts++
		if out.Starts > MaxStarts {
			return ActRollback, out, fmt.Sprintf("%s crashed %d times before connecting", m.To, out.Starts-1)
		}
		if !now.Before(m.SwappedAt.Add(Deadline)) {
			return ActRollback, out, fmt.Sprintf("%s did not connect within %s", m.To, Deadline)
		}
		return ActWatch, out, ""
	case m.State == StateRolledBack && running == m.From:
		return ActReportRolledBack, out, m.Reason
	case m.State == StatePending && running == m.From:
		return ActReportInterrupted, out, "the swap did not complete; still on " + m.From
	}
	return ActClear, out, ""
}
