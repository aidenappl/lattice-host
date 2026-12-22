package collectors

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

// Thresholds for the health checks. Each one is documented in AGENTS.md.
const (
	wearWarnPct         = 80
	tempWarnC           = 60
	timeDriftWarn       = time.Second
	timeDriftCrit       = 60 * time.Second
	checkpointWarnAge   = 7 * 24 * time.Hour
	checkpointCritAge   = 30 * 24 * time.Hour
	certWarnBefore      = 30 * 24 * time.Hour
	certCritBefore      = 7 * 24 * time.Hour
	shutdownCritWithin  = 24 * time.Hour
	overprovisionCritPc = 10
)

type event struct {
	ID       int    `json:"id"`
	Level    int    `json:"level"`
	Provider string `json:"provider"`
	Time     string `json:"time"`
	Message  string `json:"message"`
}

// healthRaw keeps each section raw: it is either the data or {error}.
type healthRaw map[string]json.RawMessage

func section[T any](raw healthRaw, key string) (T, string, bool) {
	var zero T
	b, ok := raw[key]
	if !ok || len(b) == 0 || string(b) == "null" {
		return zero, "section missing", false
	}
	var e struct {
		Error string `json:"error"`
	}
	if b[0] == '{' && json.Unmarshal(b, &e) == nil && e.Error != "" {
		return zero, e.Error, false
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		return zero, err.Error(), false
	}
	return v, "", true
}

// Health runs every check. A check that can't be read is "unknown", never
// silently ok.
func (c *Collector) Health(ctx context.Context) (protocol.Health, error) {
	var raw healthRaw
	if err := c.PS.JSON(ctx, "health", scriptHealth, &raw); err != nil {
		return protocol.Health{}, err
	}
	return BuildHealth(raw, c.lastCapacity(), c.now()), nil
}

// BuildHealth evaluates raw evidence; exported for tests and collect --once.
func BuildHealth(raw healthRaw, capRaw *capacityRaw, now time.Time) protocol.Health {
	check := func(key, status, summary string, ev map[string]any) protocol.HealthCheck {
		if ev == nil {
			ev = map[string]any{}
		}
		return protocol.HealthCheck{Key: key, Status: status, Summary: summary, Evidence: ev, ObservedAt: now}
	}
	unknown := func(key, why string) protocol.HealthCheck {
		return check(key, protocol.StatusUnknown, "could not read: "+why, map[string]any{"error": why})
	}
	var out []protocol.HealthCheck

	// disk.health
	type pdisk struct{ ID, Name, Health, Operational string }
	if disks, why, ok := section[ps.List[pdisk]](raw, "physical_disks"); !ok {
		out = append(out, unknown(protocol.CheckDiskHealth, why))
	} else {
		st, bad := protocol.StatusOK, []string{}
		for _, d := range disks {
			switch strings.ToLower(d.Health) {
			case "healthy", "0":
			case "warning", "1":
				st = worst(st, protocol.StatusWarn)
				bad = append(bad, d.Name+": "+d.Health)
			default:
				st = worst(st, protocol.StatusCrit)
				bad = append(bad, d.Name+": "+d.Health)
			}
		}
		sum := fmt.Sprintf("%d physical disks healthy", len(disks))
		if len(bad) > 0 {
			sum = strings.Join(bad, "; ")
		}
		out = append(out, check(protocol.CheckDiskHealth, st, sum, map[string]any{"disks": disks}))
	}

	// disk.reliability
	if rels, why, ok := section[ps.List[relJSON]](raw, "reliability"); !ok {
		out = append(out, unknown(protocol.CheckDiskReliability, why))
	} else {
		st, notes := protocol.StatusOK, []string{}
		for _, r := range rels {
			if v(r.ReadErrorsUncorrected)+v(r.WriteErrorsUncorrected) > 0 {
				st = worst(st, protocol.StatusCrit)
				notes = append(notes, fmt.Sprintf("%s: %.0f uncorrected errors", r.Name, v(r.ReadErrorsUncorrected)+v(r.WriteErrorsUncorrected)))
			}
			if v(r.Wear) >= wearWarnPct {
				st = worst(st, protocol.StatusWarn)
				notes = append(notes, fmt.Sprintf("%s: %.0f%% worn", r.Name, v(r.Wear)))
			}
			limit := float64(tempWarnC)
			if v(r.TemperatureMax) > 0 {
				limit = v(r.TemperatureMax) - 5
			}
			if v(r.Temperature) >= limit && v(r.Temperature) > 0 {
				st = worst(st, protocol.StatusWarn)
				notes = append(notes, fmt.Sprintf("%s: %.0f°C", r.Name, v(r.Temperature)))
			}
		}
		sum := "no uncorrected errors, wear or heat"
		if len(notes) > 0 {
			sum = strings.Join(notes, "; ")
		}
		out = append(out, check(protocol.CheckDiskReliability, st, sum, map[string]any{"disks": rels}))
	}

	// hardware.whea: fatal or error WHEA events in 7 days are crit,
	// corrected ones warn.
	out = append(out, eventCheck(raw, "whea", protocol.CheckHardwareWHEA, "WHEA events in 7 days", now, check, unknown,
		func(e event, _ time.Time) string {
			if e.Level == 1 || e.Level == 2 {
				return protocol.StatusCrit
			}
			return protocol.StatusWarn
		}))

	// os.unexpected_shutdown: Kernel-Power 41 / EventLog 6008 in 30 days
	// warn; within a day crit.
	out = append(out, eventCheck(raw, "shutdowns", protocol.CheckUnexpectedShutdown, "unexpected shutdowns in 30 days", now, check, unknown,
		func(_ event, t time.Time) string {
			if now.Sub(t) < shutdownCritWithin {
				return protocol.StatusCrit
			}
			return protocol.StatusWarn
		}))

	// disk.ntfs_events: corruption (55, 98) and bad blocks (7) are crit;
	// timeouts and resets warn.
	out = append(out, eventCheck(raw, "ntfs", protocol.CheckNTFSEvents, "disk/NTFS error events in 7 days", now, check, unknown,
		func(e event, _ time.Time) string {
			switch e.ID {
			case 7, 55, 98:
				return protocol.StatusCrit
			}
			return protocol.StatusWarn
		}))

	// vss.writers
	type text struct {
		Text   string `json:"text"`
		Source string `json:"source"`
	}
	if t, why, ok := section[text](raw, "vss"); !ok {
		out = append(out, unknown(protocol.CheckVSSWriters, why))
	} else {
		writers := ParseVSSWriters(t.Text)
		st, bad := protocol.StatusOK, []string{}
		for _, w := range writers {
			if w.LastError != "No error" || !strings.Contains(w.State, "Stable") {
				st = protocol.StatusWarn
				bad = append(bad, w.Name+": "+w.State+", "+w.LastError)
			}
		}
		sum := fmt.Sprintf("%d writers stable", len(writers))
		if len(writers) == 0 {
			st, sum = protocol.StatusUnknown, "no writers parsed"
		} else if len(bad) > 0 {
			sum = strings.Join(bad, "; ")
		}
		out = append(out, check(protocol.CheckVSSWriters, st, sum, map[string]any{"writers": writers}))
	}

	// time.drift
	if t, why, ok := section[text](raw, "time"); !ok {
		out = append(out, unknown(protocol.CheckTimeDrift, why))
	} else if off, ok := ParseStripchart(t.Text); !ok {
		out = append(out, check(protocol.CheckTimeDrift, protocol.StatusUnknown, "no offset from "+t.Source,
			map[string]any{"source": t.Source, "output": strings.TrimSpace(t.Text)}))
	} else {
		st, abs := protocol.StatusOK, time.Duration(math.Abs(float64(off)))
		if abs > timeDriftCrit {
			st = protocol.StatusCrit
		} else if abs > timeDriftWarn {
			st = protocol.StatusWarn
		}
		out = append(out, check(protocol.CheckTimeDrift, st, fmt.Sprintf("offset %s from %s", off.Round(time.Millisecond), t.Source),
			map[string]any{"source": t.Source, "offset_ms": off.Milliseconds()}))
	}

	// hyperv.services
	type svc struct {
		Name      string `json:"name"`
		Status    string `json:"status"`
		StartType string `json:"start_type"`
	}
	if svcs, why, ok := section[ps.List[svc]](raw, "services"); !ok {
		out = append(out, unknown(protocol.CheckHyperVServices, why))
	} else {
		st, notes := protocol.StatusOK, []string{}
		found := map[string]bool{}
		for _, s := range svcs {
			found[s.Name] = true
			if s.Status != "Running" {
				if s.Name == "vmms" {
					st = worst(st, protocol.StatusCrit)
				} else {
					st = worst(st, protocol.StatusWarn)
				}
				notes = append(notes, s.Name+" "+s.Status)
			}
		}
		if !found["vmms"] {
			st, notes = protocol.StatusCrit, append(notes, "vmms not installed")
		}
		sum := "vmms and vmcompute running"
		if len(notes) > 0 {
			sum = strings.Join(notes, "; ")
		}
		out = append(out, check(protocol.CheckHyperVServices, st, sum, map[string]any{"services": svcs}))
	}

	// vm.integration
	type integ struct {
		Name             string `json:"name"`
		State            string `json:"state"`
		Heartbeat        string `json:"heartbeat"`
		HeartbeatEnabled bool   `json:"heartbeat_enabled"`
	}
	if vms, why, ok := section[ps.List[integ]](raw, "integration"); !ok {
		out = append(out, unknown(protocol.CheckVMIntegration, why))
	} else {
		st, notes := protocol.StatusOK, []string{}
		for _, vm := range vms {
			if vm.HeartbeatEnabled && vm.Heartbeat != "OK" {
				st = worst(st, protocol.StatusWarn)
				notes = append(notes, vm.Name+": heartbeat "+orDash(vm.Heartbeat))
			}
			if strings.Contains(strings.ToLower(vm.State), "update") {
				st = worst(st, protocol.StatusWarn)
				notes = append(notes, vm.Name+": integration services "+vm.State)
			}
		}
		sum := fmt.Sprintf("%d running VMs answer heartbeats", len(vms))
		if len(notes) > 0 {
			sum = strings.Join(notes, "; ")
		}
		out = append(out, check(protocol.CheckVMIntegration, st, sum, map[string]any{"vms": vms}))
	}

	// checkpoints.age
	type cp struct {
		VM      string `json:"vm"`
		Name    string `json:"name"`
		Created string `json:"created"`
	}
	if cps, why, ok := section[ps.List[cp]](raw, "checkpoints"); !ok {
		out = append(out, unknown(protocol.CheckCheckpointsAge, why))
	} else {
		st, oldest := protocol.StatusOK, time.Duration(0)
		for _, c := range cps {
			t, err := time.Parse(time.RFC3339Nano, c.Created)
			if err != nil {
				continue
			}
			oldest = max(oldest, now.Sub(t))
		}
		if oldest > checkpointCritAge {
			st = protocol.StatusCrit
		} else if oldest > checkpointWarnAge {
			st = protocol.StatusWarn
		}
		sum := "no checkpoints"
		if len(cps) > 0 {
			sum = fmt.Sprintf("%d checkpoints, oldest %d days", len(cps), int(oldest.Hours()/24))
		}
		out = append(out, check(protocol.CheckCheckpointsAge, st, sum, map[string]any{"checkpoints": cps}))
	}

	// storage.overprovisioning: dynamic VHDs can still grow by max - size.
	// If that growth exceeds a volume's free space, warn; if the volume is
	// also under 10 % free, crit.
	out = append(out, overprovisioning(capRaw, check, unknown))

	// certs.expiring
	type cert struct {
		Subject    string `json:"subject"`
		Thumbprint string `json:"thumbprint"`
		NotAfter   string `json:"not_after"`
	}
	if certs, why, ok := section[ps.List[cert]](raw, "certs"); !ok {
		out = append(out, unknown(protocol.CheckCertsExpiring, why))
	} else {
		st, notes := protocol.StatusOK, []string{}
		for _, c := range certs {
			t, err := time.Parse(time.RFC3339Nano, c.NotAfter)
			if err != nil {
				continue
			}
			left := t.Sub(now)
			switch {
			case left < certCritBefore:
				st = worst(st, protocol.StatusCrit)
				notes = append(notes, fmt.Sprintf("%s expires %s", c.Subject, t.Format("2006-01-02")))
			case left < certWarnBefore:
				st = worst(st, protocol.StatusWarn)
				notes = append(notes, fmt.Sprintf("%s expires %s", c.Subject, t.Format("2006-01-02")))
			}
		}
		sum := fmt.Sprintf("%d machine certificates, none expiring within 30 days", len(certs))
		if len(notes) > 0 {
			sum = strings.Join(notes, "; ")
		}
		out = append(out, check(protocol.CheckCertsExpiring, st, sum, map[string]any{"certificates": certs}))
	}

	return protocol.Health{Checks: out}
}

type relJSON struct {
	ID                     string   `json:"id"`
	Name                   string   `json:"name"`
	Wear                   *float64 `json:"wear"`
	Temperature            *float64 `json:"temperature"`
	TemperatureMax         *float64 `json:"temperature_max"`
	ReadErrorsUncorrected  *float64 `json:"read_errors_uncorrected"`
	WriteErrorsUncorrected *float64 `json:"write_errors_uncorrected"`
	PowerOnHours           *float64 `json:"power_on_hours"`
}

func v(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

type checkFn func(key, status, summary string, ev map[string]any) protocol.HealthCheck
type unknownFn func(key, why string) protocol.HealthCheck

func eventCheck(raw healthRaw, sec, key, what string, now time.Time, check checkFn, unknown unknownFn,
	rate func(event, time.Time) string) protocol.HealthCheck {
	evs, why, ok := section[ps.List[event]](raw, sec)
	if !ok {
		return unknown(key, why)
	}
	st := protocol.StatusOK
	for _, e := range evs {
		t, _ := time.Parse(time.RFC3339Nano, e.Time)
		st = worst(st, rate(e, t))
	}
	sum := "no " + what
	if len(evs) > 0 {
		sum = fmt.Sprintf("%d %s, latest: %s", len(evs), what, evs[0].Message)
	}
	return check(key, st, sum, map[string]any{"events": evs})
}

func overprovisioning(capRaw *capacityRaw, check checkFn, unknown unknownFn) protocol.HealthCheck {
	if capRaw == nil {
		return unknown(protocol.CheckOverprovisioning, "no capacity snapshot yet")
	}
	growth := map[string]int64{}
	for _, vm := range capRaw.VMs {
		for _, d := range vm.Disks {
			if len(d.Path) >= 3 {
				growth[strings.ToUpper(d.Path[:3])] += max(0, d.MaxBytes-d.SizeBytes)
			}
		}
	}
	st, notes, ev := protocol.StatusOK, []string{}, []map[string]any{}
	for _, vol := range capRaw.Volumes {
		g := growth[strings.ToUpper(vol.Path)]
		ev = append(ev, map[string]any{"path": vol.Path, "free_bytes": vol.FreeBytes, "vhd_growth_bytes": g})
		if g > vol.FreeBytes {
			s := protocol.StatusWarn
			if vol.TotalBytes > 0 && vol.FreeBytes*100/vol.TotalBytes < overprovisionCritPc {
				s = protocol.StatusCrit
			}
			st = worst(st, s)
			notes = append(notes, fmt.Sprintf("%s: VHDs can grow %d GiB, %d GiB free", vol.Path, g>>30, vol.FreeBytes>>30))
		}
	}
	sum := "every volume can hold its VHDs at full size"
	if len(notes) > 0 {
		sum = strings.Join(notes, "; ")
	}
	return check(protocol.CheckOverprovisioning, st, sum, map[string]any{"volumes": ev})
}

var rank = map[string]int{protocol.StatusOK: 0, protocol.StatusUnknown: 1, protocol.StatusWarn: 2, protocol.StatusCrit: 3}

func worst(a, b string) string {
	if rank[b] > rank[a] {
		return b
	}
	return a
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// VSSWriter is one writer from `vssadmin list writers`.
type VSSWriter struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	LastError string `json:"last_error"`
}

var (
	reWriter    = regexp.MustCompile(`(?m)^Writer name: '(.+)'`)
	reState     = regexp.MustCompile(`(?m)^\s+State: \[\d+\] (.+?)\s*$`)
	reLastError = regexp.MustCompile(`(?m)^\s+Last error: (.+?)\s*$`)
)

// ParseVSSWriters parses vssadmin's English output.
func ParseVSSWriters(s string) []VSSWriter {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	idx := reWriter.FindAllStringSubmatchIndex(s, -1)
	out := []VSSWriter{}
	for i, m := range idx {
		end := len(s)
		if i+1 < len(idx) {
			end = idx[i+1][0]
		}
		block := s[m[0]:end]
		w := VSSWriter{Name: s[m[2]:m[3]]}
		if x := reState.FindStringSubmatch(block); x != nil {
			w.State = x[1]
		}
		if x := reLastError.FindStringSubmatch(block); x != nil {
			w.LastError = x[1]
		}
		out = append(out, w)
	}
	return out
}

var reOffset = regexp.MustCompile(`([+-]\d+(?:\.\d+)?)s`)

// ParseStripchart reads the offset from `w32tm /stripchart /dataonly`:
// "14:03:07, +00.0123456s". It refuses error lines.
func ParseStripchart(s string) (time.Duration, bool) {
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if strings.Contains(line, "error") {
			continue
		}
		if m := reOffset.FindStringSubmatch(line); m != nil {
			f, err := strconv.ParseFloat(m[1], 64)
			if err == nil {
				return time.Duration(f * float64(time.Second)), true
			}
		}
	}
	return 0, false
}
