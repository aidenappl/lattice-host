// lattice-host is the Lattice agent for Windows Server / Hyper-V parent hosts
// (APL-921). It reports inventory, metrics, health, Windows Update state and
// Hyper-V capacity to lattice-api over an outbound WebSocket, and refuses
// every write command unless host.yaml allows that module.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/aidenappl/lattice-host/agent"
	"github.com/aidenappl/lattice-host/client"
	"github.com/aidenappl/lattice-host/collectors"
	"github.com/aidenappl/lattice-host/console"
	"github.com/aidenappl/lattice-host/diskconv"
	"github.com/aidenappl/lattice-host/env"
	"github.com/aidenappl/lattice-host/hyperv"
	"github.com/aidenappl/lattice-host/imagebuild"
	"github.com/aidenappl/lattice-host/imagestore"
	"github.com/aidenappl/lattice-host/maint"
	"github.com/aidenappl/lattice-host/pdh"
	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
	"github.com/aidenappl/lattice-host/secret"
	"github.com/aidenappl/lattice-host/seed"
	"github.com/aidenappl/lattice-host/selfupdate"
	"github.com/aidenappl/lattice-host/service"
	"github.com/aidenappl/lattice-host/winops"
)

const usage = `lattice-host %s

Usage:
  lattice-host join --api <url> --token <join token>   enrol this host (once, as an administrator)
  lattice-host service install [--account A --password P] [--no-start]
                                                       also registers the SYSTEM maintenance task (below)
  lattice-host service install-helper                  register (or repair) the LatticeHostMaint task for an
                                                       existing LatticeHost service (as an administrator)
  lattice-host service uninstall|start|stop
  lattice-host run                                     run in the foreground (the service runs this)
  lattice-host collect --once --json [--only k,k]      run every collector once and print JSON
  lattice-host image import <file.vhdx> --name N [--os O] [--version V]
                                                       register a golden image (copied into the registry)
  lattice-host image list|verify [name]                show or re-hash registered images
  lattice-host image convert <in.qcow2> --out F.vhd    qcow2 (Ubuntu cloud image) to a fixed VHD, for Convert-VHD
  lattice-host image seed-iso --user-data F --meta-data F [--network-config F] --out seed.iso
                                                       write a NoCloud CIDATA seed ISO
  lattice-host version
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, usage, env.Version)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "join":
		err = cmdJoin(os.Args[2:])
	case "service":
		err = cmdService(os.Args[2:])
	case "run":
		err = cmdRun()
	case "collect":
		err = cmdCollect(os.Args[2:])
	case "image":
		err = cmdImage(os.Args[2:])
	case "maint-helper":
		// Hidden: what the LatticeHostMaint task runs, as SYSTEM.
		err = cmdMaintHelper()
	case "version", "--version", "-v":
		fmt.Println(env.Version)
	case "help", "--help", "-h":
		fmt.Printf(usage, env.Version)
	default:
		fmt.Fprintf(os.Stderr, usage, env.Version)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "lattice-host:", err)
		os.Exit(1)
	}
}

func cmdJoin(args []string) error {
	fl := flag.NewFlagSet("join", flag.ExitOnError)
	api := fl.String("api", "", "lattice-api base URL, e.g. https://lattice-api.appleby.cloud")
	token := fl.String("token", "", "single-use join token from Lattice > Servers")
	_ = fl.Parse(args)
	if *api == "" || *token == "" {
		return errors.New("join needs --api and --token")
	}
	if _, err := client.SocketURL(*api); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	host, _ := os.Hostname()
	coll := collectors.New(ps.PowerShell{}, nil, env.Dir())
	osVersion := runtime.GOOS
	if inv, err := coll.Inventory(ctx); err == nil {
		osVersion = strings.TrimSpace(inv.OS.Edition + " " + inv.OS.Version + " " + inv.OS.Build)
	}
	res, err := client.Join(ctx, *api, protocol.JoinRequest{
		JoinToken: *token, Hostname: host, OSFamily: "windows", OSVersion: osVersion,
		Hypervisor: "hyperv", AgentVersion: env.Version,
	})
	if err != nil {
		return err
	}
	if err := secret.Save(env.Dir(), res.HostToken); err != nil {
		return fmt.Errorf("store host token: %w", err)
	}
	cfg, err := env.Load(env.ConfigPath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	cfg.APIURL, cfg.ServerID = strings.TrimRight(*api, "/"), res.ServerID
	if err := env.Save(env.ConfigPath(), cfg); err != nil {
		return err
	}
	fmt.Printf("Joined as server %d. Config: %s\nNext: lattice-host service install\n", res.ServerID, env.ConfigPath())
	return nil
}

func cmdService(args []string) error {
	if len(args) == 0 {
		return errors.New("service needs install, uninstall, start or stop")
	}
	switch args[0] {
	case "install":
		fl := flag.NewFlagSet("service install", flag.ExitOnError)
		account := fl.String("account", "", `service account (default NT SERVICE\LatticeHost)`)
		password := fl.String("password", "", "service account password (not needed for virtual or managed accounts)")
		noStart := fl.Bool("no-start", false, "install without starting")
		_ = fl.Parse(args[1:])
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		// Started only once the helper is registered, so the first
		// host_capacity already reports maint_helper present.
		if err := service.Install(exe, service.InstallOptions{Account: *account, Password: *password, NoStart: true}); err != nil {
			return err
		}
		fmt.Println("Installed", service.Name)
		if err := installHelper(*account); err != nil {
			return fmt.Errorf("maintenance helper: %w (the service is installed; fix this and run lattice-host service install-helper)", err)
		}
		if *noStart {
			return nil
		}
		return service.Start()
	case "install-helper":
		_, account, err := service.Config()
		if err != nil {
			return err
		}
		if account == `NT SERVICE\`+service.Name {
			account = ""
		}
		return installHelper(account)
	case "uninstall":
		if err := maint.UninstallTask(); err != nil {
			fmt.Fprintln(os.Stderr, "remove task", maint.TaskName+":", err)
		}
		return service.Uninstall()
	case "start":
		return service.Start()
	case "stop":
		return service.Stop()
	}
	return fmt.Errorf("unknown service command %q", args[0])
}

// installHelper copies this binary (the one the administrator runs, never
// the service's own exe, which the service account may write) to the
// protected helper directory, registers LatticeHostMaint for the service's
// account (empty: NT SERVICE\LatticeHost) and sets the maint directory's
// ACL. LocalSystem (domain controllers) is already elevated and needs none.
func installHelper(account string) error {
	if maint.IsLocalSystem(account) {
		fmt.Printf("%s runs as LocalSystem: no maintenance helper needed\n", service.Name)
		return nil
	}
	sid, err := maint.AccountSID(account, service.Name)
	if err != nil {
		return err
	}
	sddl, err := maint.InstallTask(exePath(), env.Dir(), sid, env.Version)
	if err != nil {
		return err
	}
	fmt.Printf("Registered task %s: runs %q maint-helper (%s) as SYSTEM on demand; %s (%s) may run it but not change it\n  task DACL %s\n  requests in %s\n",
		maint.TaskName, maint.HelperExe(), env.Version, orDefault(account, `NT SERVICE\`+service.Name), sid, sddl, maint.Dir(env.Dir()))
	return nil
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// cmdMaintHelper serves one request from the maint directory (APL-931).
func cmdMaintHelper() error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Hour)
	defer cancel()
	logf := helperLog()
	res, err := maint.Serve(ctx, maint.Dir(env.Dir()), helperActions(),
		func(t time.Duration) ps.Executor { return ps.PowerShell{Timeout: t} }, time.Now,
		func() error { return maint.VerifyHelper(exePath(), env.Dir()) })
	if err != nil {
		logf("maint-helper: %v", err)
		return err
	}
	logf("maint-helper: job %s action %s ok=%v code=%s %s (%s)", res.JobID, res.Action, res.OK, res.Code,
		console.Redact(res.Error), res.FinishedAt.Sub(res.StartedAt).Round(time.Second))
	return nil
}

// helperLog appends to logs\maint-helper.log (SYSTEM writes it; nothing
// secret goes in).
func helperLog() func(string, ...any) {
	dir := filepath.Join(env.Dir(), "logs")
	if os.MkdirAll(dir, 0o750) == nil {
		path := filepath.Join(dir, "maint-helper.log")
		if st, err := os.Stat(path); err == nil && st.Size() > 5<<20 {
			_ = os.Rename(path, path+".1")
		}
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640); err == nil {
			l := log.New(f, "", log.LstdFlags|log.LUTC)
			return l.Printf
		}
	}
	return log.Printf
}

// privileged is the runner for the steps that need an administrator:
// in-process when this process is elevated, the SYSTEM helper when it is
// present, in-process otherwise (where they fail as before; winops refuses
// up front).
func privileged(det *maint.Detector) maint.Runner {
	actions := helperActions()
	return maint.Router{
		Mode:   det.Mode,
		Local:  maint.Local{Actions: actions, Exec: func(t time.Duration) ps.Executor { return ps.PowerShell{Timeout: t} }},
		Helper: maint.NewClient(env.Dir(), actions),
	}
}

// actionHelperUpdate replaces the helper's protected copy with a release.
const actionHelperUpdate = "helper_update"

// helperActions is winops' table plus helper_update {version}: the helper,
// as SYSTEM, downloads that release itself, checks it against the release's
// own .sha256 and its version output, refuses a downgrade, and swaps its own
// copy. The request only picks which genuine release; it carries no hash,
// URL or path.
func helperActions() map[string]maint.Action {
	acts := winops.HelperActions()
	acts[actionHelperUpdate] = maint.Action{
		Timeout:  15 * time.Minute,
		Validate: validateHelperUpdate,
		Run: func(ctx context.Context, _ ps.Executor, p any) (json.RawMessage, error) {
			return runHelperUpdate(ctx, exePath(), maint.HelperExe(), maint.HelperDir(), env.Version, p.(string), selfupdate.New(exePath(), env.Dir(), env.Version))
		},
	}
	return acts
}

func validateHelperUpdate(raw json.RawMessage) (any, error) {
	var p struct {
		Version string `json:"version"`
	}
	if err := maint.Strict(raw, &p); err != nil {
		return nil, err
	}
	if !selfupdate.ValidVersion(p.Version) {
		return nil, errors.New("version must be vX.Y.Z")
	}
	return p.Version, nil
}

// runHelperUpdate runs only inside the helper (exe is the protected copy).
func runHelperUpdate(ctx context.Context, exe, helperExe, helperDir, running, version string, up *selfupdate.Updater) (json.RawMessage, error) {
	if helperExe == "" || !maint.SameFile(exe, helperExe) {
		return nil, &maint.RefusedError{Reason: "helper_update runs only in the protected helper copy"}
	}
	updated, err := selfupdate.ReplaceWithRelease(ctx, up.HTTP, up.BaseURL, exe, running, version, up.RunVersion)
	if err != nil {
		return nil, err
	}
	if updated {
		if err := maint.WriteHelperVersion(helperDir, version); err != nil {
			return nil, err
		}
	}
	return json.Marshal(map[string]any{"updated": updated, "from": running, "to": version})
}

// syncHelper brings the helper's copy to this agent's release after an
// agent update (once per start, a minute in, so startup collection goes
// first). The helper refuses downgrades, so a rolled-back agent leaves it.
func syncHelper(ctx context.Context, det *maint.Detector, priv maint.Runner) {
	if !selfupdate.ValidVersion(env.Version) || det.Mode() != maint.Present {
		return
	}
	have := maint.ReadHelperVersion(maint.HelperDir())
	if have == env.Version {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(time.Minute):
	}
	var out map[string]any
	ctx = maint.WithWait(maint.WithJobID(ctx, "agent-helper-update"), 15*time.Minute)
	if err := priv.Do(ctx, actionHelperUpdate, map[string]string{"version": env.Version}, &out); err != nil {
		log.Printf("maint helper: update %s -> %s failed: %v (re-run lattice-host service install-helper)", have, env.Version, err)
		return
	}
	log.Printf("maint helper: %v", out)
}

func cmdRun() error {
	if service.IsService() {
		setupFileLog()
		return service.Run(runAgent)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runAgent(ctx)
}

func runAgent(ctx context.Context) error {
	// A pending self-update is settled before anything else can crash
	// (APL-1024): count this start, roll back, or arm the 5 min deadline.
	up := newUpdater()
	up.Startup(time.Now().UTC())
	cfg, err := env.Load(env.ConfigPath())
	if err != nil {
		return fmt.Errorf("config: %w (run lattice-host join first)", err)
	}
	if cfg.APIURL == "" {
		return errors.New("host.yaml has no api_url: run lattice-host join first")
	}
	token, err := secret.Load(env.Dir())
	if err != nil {
		return fmt.Errorf("host token: %w (run lattice-host join first)", err)
	}
	sampler, err := pdh.Open(collectors.CounterPaths)
	if err != nil {
		log.Printf("pdh: %v (metrics limited)", err)
		sampler = nil
	} else {
		defer sampler.Close()
	}
	coll := collectors.New(ps.PowerShell{}, sampler, env.Dir())
	det := maint.NewDetector()
	priv := privileged(det)
	coll.Search, coll.MaintHelper = priv, det.Mode
	coll.MaintHelperVersion = func() string {
		if det.Mode() != maint.Present {
			return ""
		}
		return maint.ReadHelperVersion(maint.HelperDir())
	}
	go syncHelper(ctx, det, priv)
	log.Printf("lattice-host %s starting: api %s, writable modules %v, maint helper %s", env.Version, cfg.APIURL, cfg.WritableModules, det.Mode())
	a := agent.New(cfg, coll)
	a.Writers = map[string]agent.Writer{}
	// Windows maintenance (APL-931): each command only with its own module.
	wo := winops.New(ps.PowerShell{Timeout: 3 * time.Hour})
	wo.Priv, wo.Mode = priv, det.Mode
	for _, cmd := range winops.Commands {
		if cfg.Writable(protocol.CommandModule[cmd]) {
			a.Writers[cmd] = wo.Handle
		}
	}
	if cfg.Writable(protocol.ModuleImagesBuild) {
		// Golden-image rebuild (APL-928): shares the maintenance lock, so a
		// build and a Windows maintenance command never overlap.
		ib := &imagebuild.Builder{Run: ps.PowerShell{Timeout: imagebuild.Timeout}, PS: ps.PowerShell{}, Exe: exePath(),
			BuildDir: cfg.BuildDir, AgentDir: env.Dir(), Lock: wo.Lock, Refresh: func() { a.Refresh("capacity") }}
		a.Writers[protocol.MsgImageBuild] = ib.Handle
	}
	if cfg.Writable(protocol.ModuleHyperV) {
		// Only now does anything here change the host (APL-930).
		con := console.New(ctx, nil)
		hv := hyperv.New(ps.PowerShell{Timeout: 30 * time.Minute}, env.Dir(), con)
		// vm_adopt/vm_release: show the new marker in host_capacity at once.
		hv.Refresh = func() { a.Refresh("capacity") }
		for _, cmd := range hyperv.Commands {
			a.Writers[cmd] = hv.Handle
		}
		a.ConsoleSync = con.Sync
	}
	a.OnConnected = func(s agent.Sender) { up.OnConnected(s) }
	if cfg.Writable(protocol.ModuleAgentUpdate) {
		// Self-update (APL-1024): never while another write job runs.
		up.Busy = func() bool { return a.JobsInFlight() > 1 }
		a.Writers[protocol.MsgHostUpdate] = up.Handle
	}
	return a.Run(ctx, token)
}

// exePath is this binary, symlinks resolved.
func exePath() string {
	exe, err := os.Executable()
	if err == nil {
		if p, e := filepath.EvalSymlinks(exe); e == nil {
			exe = p
		}
	}
	return exe
}

func newUpdater() *selfupdate.Updater {
	up := selfupdate.New(exePath(), env.Dir(), env.Version)
	up.IsService = service.IsService
	up.RestartArmed = service.RestartArmed
	up.Logf = log.Printf
	return up
}

// setupFileLog sends the service's log to ProgramData\Lattice\logs,
// starting a fresh file when the old one passes 10 MB.
func setupFileLog() {
	dir := filepath.Join(env.Dir(), "logs")
	if os.MkdirAll(dir, 0o750) != nil {
		return
	}
	path := filepath.Join(dir, "lattice-host.log")
	if st, err := os.Stat(path); err == nil && st.Size() > 10<<20 {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err == nil {
		log.SetOutput(f)
	}
}

func cmdCollect(args []string) error {
	fl := flag.NewFlagSet("collect", flag.ExitOnError)
	_ = fl.Bool("once", true, "collect once (the only mode)")
	_ = fl.Bool("json", true, "print JSON (the only format)")
	only := fl.String("only", "", "comma-separated subset: registration,inventory,capacity,metrics,health,updates")
	_ = fl.Parse(args)
	want := map[string]bool{}
	for _, k := range strings.Split(*only, ",") {
		if k = strings.TrimSpace(k); k != "" {
			want[k] = true
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cfg, _ := env.Load(env.ConfigPath())
	return collectOnce(ctx, cfg, want, os.Stdout)
}

// collectOnce runs each collector and prints {kind: payload | {error}}.
// Metrics take two PDH samples a second apart so rate counters have values.
func collectOnce(ctx context.Context, cfg env.Config, want map[string]bool, w io.Writer) error {
	on := func(k string) bool { return len(want) == 0 || want[k] }
	sampler, err := pdh.Open(collectors.CounterPaths)
	if err != nil {
		sampler = nil
	} else {
		defer sampler.Close()
	}
	coll := collectors.New(ps.PowerShell{Timeout: 10 * time.Minute}, sampler, env.Dir())
	det := maint.NewDetector()
	coll.Search, coll.MaintHelper = privileged(det), det.Mode
	out := map[string]any{"agent_version": env.Version, "collected_at": time.Now().UTC()}
	errOf := func(err error) any { return map[string]string{"error": err.Error()} }
	host, _ := os.Hostname()

	// Capacity first: metrics and the overprovisioning check reuse it.
	if c, err := coll.Capacity(ctx); err != nil {
		out["capacity"] = errOf(err)
	} else if on("capacity") {
		out["capacity"] = c
	}
	if on("inventory") || on("registration") {
		inv, err := coll.Inventory(ctx)
		if err != nil {
			out["inventory"] = errOf(err)
		} else {
			if on("inventory") {
				out["inventory"] = inv
			}
			if on("registration") {
				out["registration"] = collectors.Registration(inv, host, env.Version, cfg.WritableModules)
			}
		}
	}
	if on("metrics") {
		if sampler == nil {
			out["metrics_warning"] = "PDH unavailable: metrics show capacity-derived fields only"
		} else {
			_ = coll.Metrics(ctx)
			time.Sleep(time.Second)
		}
		out["metrics"] = coll.Metrics(ctx)
	}
	if on("health") {
		if h, err := coll.Health(ctx); err != nil {
			out["health"] = errOf(err)
		} else {
			out["health"] = h
		}
	}
	if on("updates") {
		if u, err := coll.Updates(ctx); err != nil {
			out["updates"] = errOf(err)
		} else {
			out["updates"] = u
		}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func cmdImage(args []string) error {
	if len(args) == 0 {
		return errors.New("image needs import, list, verify, convert or seed-iso")
	}
	switch args[0] {
	case "import":
		fl := flag.NewFlagSet("image import", flag.ExitOnError)
		name := fl.String("name", "", "registry name, e.g. ubuntu-2404 (what vm_create's image refers to)")
		osName := fl.String("os", "", "OS label, e.g. \"Ubuntu 24.04 LTS\"")
		version := fl.String("version", "", "version (default: the file's date, YYYY.MM.DD)")
		// The file may come before or after the flags.
		rest := args[1:]
		var files []string
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			files, rest = rest[:1], rest[1:]
		}
		_ = fl.Parse(rest)
		files = append(files, fl.Args()...)
		if len(files) != 1 || *name == "" {
			return errors.New("usage: image import <file.vhdx> --name N [--os O] [--version V]")
		}
		last := -1
		img, err := imagestore.Import(env.Dir(), files[0], imagestore.ImportOptions{Name: *name, OS: *osName, Version: *version,
			Progress: func(done, total int64) {
				if total > 0 {
					if pct := int(done * 100 / total); pct/10 != last/10 {
						last = pct
						fmt.Fprintf(os.Stderr, "\r  copying %d%%", pct)
					}
				}
			}})
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return err
		}
		b, _ := json.MarshalIndent(img, "", "  ")
		fmt.Println(string(b))
		return nil
	case "convert":
		fl := flag.NewFlagSet("image convert", flag.ExitOnError)
		out := fl.String("out", "", "output .vhd")
		rest := args[1:]
		var files []string
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			files, rest = rest[:1], rest[1:]
		}
		_ = fl.Parse(rest)
		files = append(files, fl.Args()...)
		if len(files) != 1 || *out == "" {
			return errors.New("usage: image convert <in.qcow2> --out F.vhd")
		}
		return diskconv.Qcow2ToVHD(files[0], *out)
	case "seed-iso":
		return cmdSeedISO(args[1:])
	case "list":
		b, _ := json.MarshalIndent(imagestore.List(env.Dir()), "", "  ")
		fmt.Println(string(b))
		return nil
	case "verify":
		var bad []string
		for _, img := range imagestore.List(env.Dir()) {
			if len(args) > 1 && img.Name != args[1] {
				continue
			}
			if err := imagestore.Verify(img); err != nil {
				bad = append(bad, err.Error())
				continue
			}
			fmt.Printf("%s %s ok\n", img.Name, img.Version)
		}
		if len(bad) > 0 {
			return errors.New(strings.Join(bad, "; "))
		}
		return nil
	}
	return fmt.Errorf("unknown image command %q", args[0])
}

// cmdSeedISO writes a NoCloud seed ISO (label CIDATA) from files, with the
// same pure-Go writer vm_create uses (APL-928 golden-image build).
func cmdSeedISO(args []string) error {
	fl := flag.NewFlagSet("image seed-iso", flag.ContinueOnError)
	ud := fl.String("user-data", "", "user-data file")
	md := fl.String("meta-data", "", "meta-data file")
	nc := fl.String("network-config", "", "network-config file (optional)")
	out := fl.String("out", "", "output ISO")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *ud == "" || *md == "" || *out == "" {
		return errors.New("usage: image seed-iso --user-data F --meta-data F [--network-config F] --out seed.iso")
	}
	var f seed.Files
	var err error
	if f.UserData, err = os.ReadFile(*ud); err != nil {
		return err
	}
	if f.MetaData, err = os.ReadFile(*md); err != nil {
		return err
	}
	if *nc != "" {
		if f.NetworkConfig, err = os.ReadFile(*nc); err != nil {
			return err
		}
	}
	var buf bytes.Buffer
	if err := seed.WriteISO(&buf, f, time.Now()); err != nil {
		return err
	}
	return os.WriteFile(*out, buf.Bytes(), 0o644)
}
