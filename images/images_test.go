// Package images holds the Packer templates and cloud-init seed templates;
// this test checks the seed contract lattice-api fills (AGENTS.md).
package images

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var rePlaceholder = regexp.MustCompile(`\{\{([a-z_]+)\}\}`)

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
	for _, must := range []string{"rm -f /opt/lattice-runner/.env", "rm -f /etc/ssh/ssh_host_*", "truncate -s 0 /etc/machine-id",
		"cloud-init clean", "passwd -l packer", "rm -f /etc/sudoers.d/packer"} {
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
	for _, must := range []string{"datasource_list: [ NoCloud, None ]", "console=ttyS0", "hv-kvp-daemon", "growpart"} {
		if !strings.Contains(cfg, must) {
			t.Errorf("provision.sh lost %q", must)
		}
	}
}

// Packer's hyperv builder learns the build VM's IP only through KVP, so the
// autoinstalled system must ship hv-kvp-daemon before Packer can SSH in
// (provision.sh runs after that). Without it the build times out on SSH.
func TestAutoinstallReportsIPOverKVP(t *testing.T) {
	b, err := os.ReadFile("ubuntu-2404/http/user-data")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Autoinstall struct {
			Packages     []string `yaml:"packages"`
			LateCommands []string `yaml:"late-commands"`
		} `yaml:"autoinstall"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("http/user-data is not YAML: %v", err)
	}
	for _, p := range []string{"openssh-server", "hyperv-daemons"} {
		if !slices.Contains(doc.Autoinstall.Packages, p) {
			t.Errorf("autoinstall packages %v lack %s", doc.Autoinstall.Packages, p)
		}
	}
	if !slices.ContainsFunc(doc.Autoinstall.LateCommands, func(c string) bool { return strings.Contains(c, "enable hv-kvp-daemon") }) {
		t.Error("late-commands must enable hv-kvp-daemon")
	}
	hcl, err := os.ReadFile("ubuntu-2404/ubuntu-2404.pkr.hcl")
	if err != nil {
		t.Fatal(err)
	}
	if m := regexp.MustCompile(`boot_wait\s*=\s*"(\d+)s"`).FindSubmatch(hcl); m == nil || len(m[1]) < 2 {
		t.Errorf("boot_wait must be at least 10s (GRUB on a Gen 2 DVD boot can take longer than 5s to appear)")
	}
}
