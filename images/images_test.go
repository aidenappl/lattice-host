package images

// These tests check the seed contract lattice-api fills (AGENTS.md) and the
// image build files.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var rePlaceholder = regexp.MustCompile(`\{\{([a-z0-9_]+)\}\}`)

// render does what lattice-api must: every {{name}} becomes json(value).
func render(t *testing.T, path string, vars map[string]any) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return rePlaceholder.ReplaceAllStringFunc(string(b), func(m string) string {
		v, ok := vars[rePlaceholder.FindStringSubmatch(m)[1]]
		if !ok {
			t.Fatalf("%s: no value for %s", path, m)
		}
		j, _ := json.Marshal(v)
		return string(j)
	})
}

func placeholders(t *testing.T, path string) []string {
	b, _ := os.ReadFile(path)
	var out []string
	for _, m := range rePlaceholder.FindAllStringSubmatch(string(b), -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	slices.Sort(out)
	return out
}

func TestSeedContract(t *testing.T) {
	// The documented placeholder set; T7 fills exactly these.
	if got := placeholders(t, "ubuntu-2404/cloud-init/user-data.tmpl"); !slices.Equal(got,
		[]string{"hostname", "orchestrator_url", "ssh_authorized_keys", "worker_name", "worker_token"}) {
		t.Fatalf("user-data placeholders = %v", got)
	}
	if got := placeholders(t, "ubuntu-2404/cloud-init/meta-data.tmpl"); !slices.Equal(got, []string{"hostname", "instance_id"}) {
		t.Fatalf("meta-data placeholders = %v", got)
	}

	// A hostile token must stay one argv element, not YAML or shell.
	token := "tok\" ; rm -rf / #\n- evil: [x]"
	ud := render(t, "ubuntu-2404/cloud-init/user-data.tmpl", map[string]any{
		"hostname": "lattice-vm-12", "ssh_authorized_keys": []string{"ssh-ed25519 AAAAC3Nza test@x"},
		"orchestrator_url": "wss://lattice-api.appleby.cloud/ws/worker", "worker_token": token, "worker_name": "lattice-vm-12",
	})
	if !strings.HasPrefix(ud, "#cloud-config\n") {
		t.Fatal("user-data must start with #cloud-config")
	}
	var doc struct {
		Hostname string `yaml:"hostname"`
		Users    []struct {
			Name string   `yaml:"name"`
			Keys []string `yaml:"ssh_authorized_keys"`
		} `yaml:"users"`
		SSHPwauth bool    `yaml:"ssh_pwauth"`
		Runcmd    [][]any `yaml:"runcmd"`
	}
	if err := yaml.Unmarshal([]byte(ud), &doc); err != nil {
		t.Fatalf("rendered user-data is not YAML: %v\n%s", err, ud)
	}
	if doc.Hostname != "lattice-vm-12" || len(doc.Users) != 1 || doc.Users[0].Keys[0] != "ssh-ed25519 AAAAC3Nza test@x" || doc.SSHPwauth {
		t.Errorf("doc = %+v", doc)
	}
	enrol := doc.Runcmd[0]
	if len(enrol) != 7 || enrol[0] != "sh" || enrol[5] != token || enrol[4] != "wss://lattice-api.appleby.cloud/ws/worker" {
		t.Errorf("enrol argv = %q", enrol)
	}
	if fmt.Sprint(doc.Runcmd[1]) != "[systemctl enable --now lattice-runner.service]" {
		t.Errorf("start = %v", doc.Runcmd[1])
	}

	md := render(t, "ubuntu-2404/cloud-init/meta-data.tmpl", map[string]any{"instance_id": "lattice-vm-12-1", "hostname": "lattice-vm-12"})
	var meta map[string]string
	if err := yaml.Unmarshal([]byte(md), &meta); err != nil || meta["instance-id"] != "lattice-vm-12-1" {
		t.Errorf("meta-data = %v %v", meta, err)
	}
	nc := render(t, "ubuntu-2404/cloud-init/network-config.dhcp", map[string]any{"mac": "00:15:5d:0a:0b:0c"})
	if err := yaml.Unmarshal([]byte(nc), &map[string]any{}); err != nil {
		t.Errorf("network-config: %v", err)
	}
}

// The runner unit baked into the image must stay byte-identical to
// lattice-runner's serviceTemplate (as its own update.sh is).
func TestRunnerUnitMatchesRunner(t *testing.T) {
	b, _ := os.ReadFile("ubuntu-2404/scripts/provision.sh")
	s := string(b)
	i, j := strings.Index(s, "<<'UNIT'\n"), strings.Index(s, "\nUNIT\n")
	if i < 0 || j < 0 {
		t.Fatal("unit heredoc not found")
	}
	unit := s[i+len("<<'UNIT'\n") : j+1]
	if !strings.Contains(unit, "PartOf=docker.service") || strings.Contains(unit, "Requires=docker.service") ||
		!strings.Contains(unit, "EnvironmentFile=/opt/lattice-runner/.env") {
		t.Errorf("unit drifted from lattice-runner cmd/setup.go:\n%s", unit)
	}
	runner, err := os.ReadFile(os.Getenv("HOME") + "/Repos/Personal/lattice-runner/cmd/setup.go")
	if err != nil {
		t.Skip("lattice-runner checkout not present")
	}
	if !strings.Contains(string(runner), "const serviceTemplate = `"+unit+"`") {
		t.Error("unit is not byte-identical to lattice-runner serviceTemplate")
	}
}

func TestNoSecretsBakedIn(t *testing.T) {
	cleanup, _ := os.ReadFile("ubuntu-2404/scripts/cleanup.sh")
	for _, must := range []string{"rm -f /opt/lattice-runner/.env", "rm -f /etc/ssh/ssh_host_*", "cloud-init clean --logs --seed --machine-id", "rm -f /etc/netplan/50-cloud-init.yaml"} {
		if !strings.Contains(string(cleanup), must) {
			t.Errorf("cleanup.sh lost %q", must)
		}
	}
	prov, _ := os.ReadFile("ubuntu-2404/scripts/provision.sh")
	if strings.Contains(string(prov), "systemctl enable lattice-runner") || strings.Contains(string(prov), "WORKER_TOKEN") {
		t.Error("provision.sh enrols or enables the runner; the seed must")
	}
	if strings.Contains(string(prov), "api.github.com") || !strings.Contains(string(prov), "git ls-remote --tags --refs") || !strings.Contains(string(prov), "sort -V") {
		t.Error("runner tag must come from git ls-remote (sort -V), never api.github.com")
	}
	if regexp.MustCompile(`GO_VERSION="[0-9]`).Match(prov) || !strings.Contains(string(prov), `"$build/src/go.mod"`) || !strings.Contains(string(prov), "GOTOOLCHAIN=local") {
		t.Error("Go must come from the runner's go.mod with GOTOOLCHAIN=local")
	}
	cfg := string(prov)
	for _, must := range []string{"datasource_list: [ NoCloud, None ]", "99-lattice.cfg", "console=ttyS0", "hv-kvp-daemon", "growpart"} {
		if !strings.Contains(cfg, must) {
			t.Errorf("provision.sh lost %q", must)
		}
	}
	// Debian package names that Ubuntu 24.04 does not have: apt fails the
	// whole build on them (hyperv-daemons did, on the first cloud-image build).
	// cloud-init runs the build with no HOME: Go needs its paths spelled out.
	for _, must := range []string{"HOME=/root", "GOMODCACHE=", "GOCACHE="} {
		if !strings.Contains(cfg, must) {
			t.Errorf("provision.sh must export %s (cloud-init runcmd has no HOME)", must)
		}
	}
	for _, bad := range []string{"hyperv-daemons"} {
		if regexp.MustCompile(`apt-get install[^\n]*(\\\n[^\n]*)*\b` + regexp.QuoteMeta(bad) + `\b`).MatchString(cfg) {
			t.Errorf("provision.sh installs %q, which Ubuntu 24.04 does not ship", bad)
		}
	}
}

// The build seed (build.ps1 renders it) must be valid YAML that writes the
// repo's scripts verbatim, runs build.sh with the ref as argv, and reports
// both console markers build.ps1 waits for.
func TestBuildUserData(t *testing.T) {
	prov, _ := os.ReadFile("ubuntu-2404/scripts/provision.sh")
	clean, _ := os.ReadFile("ubuntu-2404/scripts/cleanup.sh")
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	ud := render(t, "ubuntu-2404/build/user-data.tmpl", map[string]any{
		"provision_b64": b64(prov), "cleanup_b64": b64(clean), "runner_ref": "latest", "image_version": "2026.12.22",
	})
	if !strings.HasPrefix(ud, "#cloud-config\n") {
		t.Fatal("must start with #cloud-config")
	}
	var doc struct {
		Users      []any               `yaml:"users"`
		WriteFiles []map[string]string `yaml:"write_files"`
		Runcmd     [][]string          `yaml:"runcmd"`
	}
	if err := yaml.Unmarshal([]byte(ud), &doc); err != nil {
		t.Fatalf("build user-data is not YAML: %v\n%s", err, ud)
	}
	if doc.Users == nil || len(doc.Users) != 0 {
		t.Errorf("users must be an explicit empty list (no default ubuntu user), got %v", doc.Users)
	}
	files := map[string]string{}
	for _, f := range doc.WriteFiles {
		c := f["content"]
		if f["encoding"] == "b64" {
			d, err := base64.StdEncoding.DecodeString(c)
			if err != nil {
				t.Fatal(err)
			}
			c = string(d)
		}
		files[f["path"]] = c
	}
	if files["/root/provision.sh"] != string(prov) || files["/root/cleanup.sh"] != string(clean) {
		t.Error("scripts not written verbatim")
	}
	build := files["/root/build.sh"]
	for _, must := range []string{"LATTICE_BUILD_OK", "LATTICE_BUILD_FAILED provision", "LATTICE_BUILD_FAILED cleanup", "/dev/ttyS0", "poweroff"} {
		if !strings.Contains(build, must) {
			t.Errorf("build.sh lacks %q", must)
		}
	}
	// serial-getty@ttyS0 hangs the port up when it starts; a script holding
	// ttyS0 open as its stdout then dies with EIO (the first real build did).
	if regexp.MustCompile(`(provision|cleanup)\.sh[^\n]*>\s*"?(/dev/ttyS0|\$out)`).MatchString(build) {
		t.Error("build.sh must not run provision/cleanup with stdout on /dev/ttyS0: log to /run and reopen the port per line")
	}
	if fmt.Sprint(doc.Runcmd) != "[[bash /root/build.sh latest 2026.12.22]]" {
		t.Errorf("runcmd = %v", doc.Runcmd)
	}
	ps1, err := os.ReadFile("ubuntu-2404/build.ps1")
	if err != nil {
		t.Fatal(err)
	}
	for _, must := range []string{"LATTICE_BUILD_OK", "SHA256SUMS", "image convert", "image seed-iso", "image import", "MicrosoftUEFICertificateAuthority", "finally"} {
		if !strings.Contains(string(ps1), must) {
			t.Errorf("build.ps1 lacks %q", must)
		}
	}
}

// image_build runs the copy embedded in lattice-host.exe: it must be
// byte-identical to the repo files and include everything build.ps1 reads
// through $PSScriptRoot.
func TestEmbeddedBuildFiles(t *testing.T) {
	ps1, err := os.ReadFile("ubuntu-2404/build.ps1")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"build.ps1"}
	for _, m := range regexp.MustCompile(`\$PSScriptRoot\\([A-Za-z0-9_.\\-]+)`).FindAllStringSubmatch(string(ps1), -1) {
		want = append(want, strings.ReplaceAll(m[1], `\`, "/"))
	}
	if len(want) < 4 {
		t.Fatalf("build.ps1 references only %v", want)
	}
	for _, rel := range want {
		emb, err := Build.ReadFile(BuildRoot + "/" + rel)
		if err != nil {
			t.Errorf("%s is not embedded: %v", rel, err)
			continue
		}
		repo, _ := os.ReadFile("ubuntu-2404/" + rel)
		if string(emb) != string(repo) {
			t.Errorf("%s: embedded copy differs from the repo", rel)
		}
	}
}
