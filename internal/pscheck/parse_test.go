// Package pscheck parses every PowerShell script lattice-host ships with
// PowerShell's own parser, so a script that cannot even parse (the v0.0.5
// inventory: a helper named Try, a keyword) fails CI instead of a host.
package pscheck

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/aidenappl/lattice-host/ps"
)

// scriptsInRepo returns every string const/var named script* in the repo's
// non-test Go files, keyed "<file>:<name>", and every *.ps1 file, keyed by
// its path (images/ubuntu-2404/build.ps1).
func scriptsInRepo(t *testing.T) map[string]string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(path, ".ps1") {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			out[rel] = string(b)
			return nil
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		ast.Inspect(f, func(n ast.Node) bool {
			vs, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for i, name := range vs.Names {
				if i >= len(vs.Values) || !strings.HasPrefix(name.Name, "script") {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Errorf("%s:%s is not a plain string literal; the parse check can't read it", rel, name.Name)
					continue
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Errorf("%s:%s: %v", rel, name.Name, err)
					continue
				}
				out[rel+":"+name.Name] = s
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// check.ps1 reads {name: source} JSON on stdin and prints {name: [errors]}:
// parse errors, plus functions named after a keyword (callable only as
// "& name", and "Name { }" parses as the keyword).
const checkPS1 = `
$in = [Console]::In.ReadToEnd() | ConvertFrom-Json
$kw = 'begin','break','catch','class','clean','continue','data','define','do','dynamicparam','else','elseif','end','enum','exit','filter','finally','for','foreach','from','function','hidden','if','in','param','process','return','static','switch','throw','trap','try','until','using','var','while','workflow','parallel','sequence','inlinescript'
$res = [ordered]@{}
foreach ($p in $in.PSObject.Properties) {
  $errs = $null; $tokens = $null
  $ast = [System.Management.Automation.Language.Parser]::ParseInput($p.Value, [ref]$tokens, [ref]$errs)
  $msgs = @($errs | ForEach-Object { "line $($_.Extent.StartLineNumber): $($_.Message)" })
  $fns = $ast.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $true)
  foreach ($f in $fns) { if ($kw -contains $f.Name.ToLower()) { $msgs += "line $($f.Extent.StartLineNumber): function '$($f.Name)' is a PowerShell keyword" } }
  $res[$p.Name] = $msgs
}
$res | ConvertTo-Json -Depth 3 -Compress
`

func TestScriptsParse(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("pwsh is not on PATH in CI; the workflow must install it")
		}
		t.Skip("pwsh not on PATH")
	}
	scripts := scriptsInRepo(t)
	if _, ok := scripts[filepath.Join("images", "ubuntu-2404", "build.ps1")]; !ok {
		t.Fatal("build.ps1 was not picked up")
	}
	if len(scripts) < 21 {
		t.Fatalf("found only %d scripts; the scan is broken", len(scripts))
	}
	// What actually reaches powershell.exe: the one-line wrapper around ps.prelude.
	scripts["ps:StdinPayload"] = ps.StdinPayload("[pscustomobject]@{\n a = 1\n} | ConvertTo-Json\n")

	in, _ := json.Marshal(scripts)
	cmd := exec.Command(pwsh, "-NoProfile", "-NonInteractive", "-Command", checkPS1)
	cmd.Stdin = strings.NewReader(string(in))
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("pwsh: %v", err)
	}
	var res map[string][]string
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatalf("pwsh output: %v: %s", err, b)
	}
	if len(res) != len(scripts) {
		t.Fatalf("checked %d of %d scripts", len(res), len(scripts))
	}
	for name, errs := range res {
		for _, e := range errs {
			t.Errorf("%s: %s", name, e)
		}
	}
	t.Logf("parsed %d scripts", len(scripts))
}
