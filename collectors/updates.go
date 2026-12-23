package collectors

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aidenappl/lattice-host/maint"
	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

// searchRaw is scriptUpdatesSearch's output.
type searchRaw struct {
	CheckOK    bool    `json:"check_ok"`
	CheckError *string `json:"check_error"`
	Pending    ps.List[struct {
		UpdateID       string          `json:"update_id"`
		KB             ps.List[string] `json:"kb"`
		Title          string          `json:"title"`
		Categories     ps.List[string] `json:"categories"`
		Severity       string          `json:"severity"`
		SizeBytes      int64           `json:"size_bytes"`
		Released       *string         `json:"released"`
		RebootBehavior int             `json:"reboot_behavior"`
	}] `json:"pending"`
	History ps.List[struct {
		UpdateID   string `json:"update_id"`
		Title      string `json:"title"`
		ResultCode int    `json:"result_code"`
		HResult    int64  `json:"hresult"`
		Date       string `json:"date"`
	}] `json:"history"`
}

// updatesRaw is the search plus scriptUpdates' output.
type updatesRaw struct {
	searchRaw
	Reboot struct {
		CBS        bool `json:"cbs"`
		WU         bool `json:"wu"`
		FileRename bool `json:"file_rename"`
	} `json:"reboot"`
	Licence struct {
		Error         string `json:"error"`
		Name          string `json:"name"`
		Description   string `json:"description"`
		LicenseStatus int    `json:"license_status"`
		GraceMinutes  int64  `json:"grace_minutes"`
		SKURearms     int    `json:"sku_rearms"`
		WindowsRearms int    `json:"windows_rearms"`
	} `json:"licence"`
	Defender struct {
		Error              string `json:"error"`
		Enabled            bool   `json:"enabled"`
		DefinitionsVersion string `json:"definitions_version"`
		DefinitionsUpdated string `json:"definitions_updated"`
	} `json:"defender"`
}

// state.json keeps what must survive restarts: when a pending reboot was
// first seen.
type hostState struct {
	RebootPendingSince *time.Time `json:"reboot_pending_since,omitempty"`
}

func (c *Collector) statePath() string { return filepath.Join(c.Dir, "state.json") }

func (c *Collector) loadState() hostState {
	var s hostState
	if b, err := os.ReadFile(c.statePath()); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

func (c *Collector) saveState(s hostState) {
	b, _ := json.Marshal(s)
	_ = os.MkdirAll(c.Dir, 0o750)
	_ = os.WriteFile(c.statePath(), b, 0o640)
}

// Updates is host_updates. A failed WUA search still reports reboot,
// licence and Defender state, with check_ok false.
func (c *Collector) Updates(ctx context.Context) (protocol.Updates, error) {
	var raw updatesRaw
	if err := c.PS.JSON(ctx, "updates", scriptUpdates, &raw); err != nil {
		return protocol.Updates{}, err
	}
	raw.searchRaw = c.search(ctx)
	st := c.loadState()
	u := BuildUpdates(raw, st.RebootPendingSince, c.now())
	if !equalTime(u.RebootPendingSince, st.RebootPendingSince) {
		st.RebootPendingSince = u.RebootPendingSince
		c.saveState(st)
	}
	return u, nil
}

// search runs the Windows Update search; a failure becomes check_ok false
// with the reason (the helper being busy with a maintenance command, or the
// agent lacking both elevation and the helper).
func (c *Collector) search(ctx context.Context) searchRaw {
	var s searchRaw
	var err error
	if c.Search != nil {
		err = c.Search.Do(maint.WithJobID(ctx, "collector-updates"), "updates_search", nil, &s)
	} else {
		err = c.PS.JSON(ctx, "updates_search", scriptUpdatesSearch, &s)
	}
	if err == nil {
		if !s.CheckOK && s.CheckError != nil && c.MaintHelper != nil && c.MaintHelper() == maint.Missing {
			msg := *s.CheckError + " (the agent is not elevated and the " + maint.TaskName + " task is missing: run lattice-host service install-helper)"
			s.CheckError = &msg
		}
		return s
	}
	msg := err.Error()
	return searchRaw{CheckError: &msg}
}

func equalTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// Windows' LicenseStatus values.
var licenceStatus = []string{"unlicensed", "licensed", "oob_grace", "oot_grace", "non_genuine_grace", "notification", "extended_grace"}

// wuaResult maps OperationResultCode.
var wuaResult = map[int]string{2: "succeeded", 3: "succeeded", 4: "failed", 5: "aborted"}

// BuildUpdates turns the raw script output into host_updates. since is the
// stored first-seen time of a pending reboot.
func BuildUpdates(raw updatesRaw, since *time.Time, now time.Time) protocol.Updates {
	u := protocol.Updates{
		CheckedAt: now, CheckOK: raw.CheckOK, Source: "windows_update",
		Pending: []protocol.PendingUpdate{}, History: []protocol.UpdateHistory{}, RebootReasons: []string{},
	}
	if raw.CheckError != nil {
		u.CheckError = *raw.CheckError
	}
	for _, p := range raw.Pending {
		id := p.UpdateID
		if len(p.KB) > 0 {
			id = "KB" + p.KB[0]
		}
		u.Pending = append(u.Pending, protocol.PendingUpdate{
			ID: id, Title: p.Title, Classification: classify(p.Categories), Severity: strings.ToLower(p.Severity),
			SizeBytes: p.SizeBytes, ReleasedAt: parseTime(p.Released),
			// InstallationBehavior.RebootBehavior: 0 never, 1 always, 2 can request.
			RebootRequired: p.RebootBehavior != 0,
		})
	}
	for _, h := range raw.History {
		res, ok := wuaResult[h.ResultCode]
		if !ok {
			res = "aborted"
		}
		u.History = append(u.History, protocol.UpdateHistory{
			ID: kbFromTitle(h.Title, h.UpdateID), Title: h.Title, Result: res,
			HResult: fmt.Sprintf("0x%08X", uint32(h.HResult)), InstalledAt: parseTime(&h.Date),
		})
	}
	if raw.Reboot.CBS {
		u.RebootReasons = append(u.RebootReasons, "component_based_servicing")
	}
	if raw.Reboot.WU {
		u.RebootReasons = append(u.RebootReasons, "windows_update")
	}
	if raw.Reboot.FileRename {
		u.RebootReasons = append(u.RebootReasons, "pending_file_rename")
	}
	u.RebootPending = len(u.RebootReasons) > 0
	if u.RebootPending {
		if since != nil {
			u.RebootPendingSince = since
		} else {
			t := now
			u.RebootPendingSince = &t
		}
	}

	l := raw.Licence
	if l.Error != "" {
		u.Licence = protocol.Licence{Status: "unknown"}
	} else {
		st := "unknown"
		if l.LicenseStatus >= 0 && l.LicenseStatus < len(licenceStatus) {
			st = licenceStatus[l.LicenseStatus]
		}
		rearms := min(l.SKURearms, l.WindowsRearms)
		u.Licence = protocol.Licence{
			Name: l.Name, Status: st, RearmsRemaining: &rearms,
			Eval: strings.Contains(strings.ToUpper(l.Description), "EVAL") || strings.Contains(strings.ToLower(l.Name), "eval"),
		}
		if l.GraceMinutes > 0 {
			t := now.Add(time.Duration(l.GraceMinutes) * time.Minute).Truncate(time.Minute)
			u.Licence.ExpiresAt = &t
		}
	}

	d := raw.Defender
	if d.Error == "" {
		u.Defender = protocol.Defender{Enabled: d.Enabled, DefinitionsVersion: d.DefinitionsVersion}
		if t := parseTime(&d.DefinitionsUpdated); t != nil {
			u.Defender.DefinitionsAgeHours = float64(int(now.Sub(*t).Hours()*10)) / 10
		}
	}
	return u
}

func classify(cats []string) string {
	for _, want := range []string{"Security Updates", "Critical Updates", "Update Rollups", "Definition Updates", "Drivers", "Feature Packs", "Service Packs", "Updates"} {
		if slices.Contains(cats, want) {
			return strings.ToLower(strings.ReplaceAll(want, " ", "_"))
		}
	}
	if len(cats) > 0 {
		return strings.ToLower(strings.ReplaceAll(cats[0], " ", "_"))
	}
	return "other"
}

var reKB = regexp.MustCompile(`\bKB\d{6,8}\b`)

func kbFromTitle(title, fallback string) string {
	if m := reKB.FindString(title); m != "" {
		return m
	}
	return fallback
}

func parseTime(s *string) *time.Time {
	if s == nil || *s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, *s)
	if err != nil || t.Year() < 1980 {
		return nil
	}
	t = t.UTC()
	return &t
}
