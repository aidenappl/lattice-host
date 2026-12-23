package collectors

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aidenappl/lattice-host/maint"
	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

// runnerFunc is a maint.Runner for tests.
type runnerFunc func(ctx context.Context, action string, params, out any) error

func (f runnerFunc) Do(ctx context.Context, action string, params, out any) error {
	return f(ctx, action, params, out)
}

// The non-admin agent's own search fails with E_ACCESSDENIED (Sterling,
// APL-931); with the helper the search goes there and host_updates shows
// the real pending updates.
func TestUpdatesSearchThroughHelper(t *testing.T) {
	c := newTest(t)
	f := c.PS.(*ps.Fake)
	f.Outputs["updates_search"] = `{"check_ok":false,"check_error":"Exception from HRESULT: 0x80070005 (E_ACCESSDENIED)","pending":[],"history":[]}`
	var got []string
	c.Search = runnerFunc(func(ctx context.Context, action string, params, out any) error {
		got = append(got, action)
		if params != nil {
			t.Errorf("updates_search takes no params, got %v", params)
		}
		return json.Unmarshal([]byte(fixtures(t).Outputs["updates_search"]), out)
	})
	c.MaintHelper = func() string { return maint.Present }
	u, err := c.Updates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "updates_search" {
		t.Errorf("helper actions = %v", got)
	}
	for _, n := range f.Calls {
		if n == "updates_search" {
			t.Error("the search ran in-process as well")
		}
	}
	if !u.CheckOK || len(u.Pending) != 1 || u.Pending[0].ID != "KB5048654" || len(u.History) != 2 {
		t.Errorf("updates = %+v", u)
	}
	// Licence, reboot and Defender still come from the agent's own read.
	if !u.Licence.Eval || !u.RebootPending || !u.Defender.Enabled {
		t.Errorf("rest = %+v", u)
	}
}

func TestUpdatesSearchFailureKeepsTheRest(t *testing.T) {
	c := newTest(t)
	c.Search = runnerFunc(func(context.Context, string, any, any) error { return maint.ErrBusy })
	u, err := c.Updates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if u.CheckOK || !strings.Contains(u.CheckError, "busy") || len(u.Pending) != 0 {
		t.Errorf("updates = %+v", u)
	}
	if !u.Licence.Eval || !u.RebootPending {
		t.Errorf("licence/reboot lost: %+v", u)
	}
}

func TestUpdatesSearchDeniedSaysHowToFix(t *testing.T) {
	c := newTest(t)
	c.PS.(*ps.Fake).Outputs["updates_search"] = `{"check_ok":false,"check_error":"Exception from HRESULT: 0x80070005 (E_ACCESSDENIED)"}`
	c.MaintHelper = func() string { return maint.Missing }
	u, _ := c.Updates(context.Background())
	if u.CheckOK || !strings.Contains(u.CheckError, "E_ACCESSDENIED") || !strings.Contains(u.CheckError, "install-helper") {
		t.Errorf("check_error = %q", u.CheckError)
	}
	c.MaintHelper = func() string { return maint.NotNeeded }
	if u, _ := c.Updates(context.Background()); strings.Contains(u.CheckError, "install-helper") {
		t.Errorf("hint without a missing helper: %q", u.CheckError)
	}
}

func TestCapacityReportsMaintHelper(t *testing.T) {
	c := newTest(t)
	cp, err := c.Capacity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(cp); strings.Contains(string(b), "maint_helper") {
		t.Errorf("maint_helper without a reporter: %s", b)
	}
	for _, m := range []string{maint.NotNeeded, maint.Present, maint.Missing} {
		c.MaintHelper = func() string { return m }
		cp, _ := c.Capacity(context.Background())
		b, _ := json.Marshal(cp)
		var back struct {
			MaintHelper string `json:"maint_helper"`
		}
		_ = json.Unmarshal(b, &back)
		if back.MaintHelper != m {
			t.Errorf("maint_helper = %q, want %q", back.MaintHelper, m)
		}
	}
	c.MaintHelperVersion = func() string { return "v0.9.1" }
	if cp, _ := c.Capacity(context.Background()); cp.MaintHelperVersion != "v0.9.1" {
		t.Errorf("maint_helper_version = %q", cp.MaintHelperVersion)
	}
	if protocol.MaintHelperPresent != maint.Present {
		t.Error("maint and protocol disagree")
	}
}
