// Package images holds the golden-image build (build.ps1, the build seed,
// provision and cleanup scripts) and the worker cloud-init seed templates.
// The build files are embedded so image_build (module images.build) can run
// them on a host that has only lattice-host.exe.
package images

import "embed"

// Build is everything build.ps1 reads, at its repo-relative paths under
// ubuntu-2404/ (build.ps1 finds the rest through $PSScriptRoot).
//
//go:embed ubuntu-2404/build.ps1 ubuntu-2404/build/user-data.tmpl ubuntu-2404/scripts/provision.sh ubuntu-2404/scripts/cleanup.sh
var Build embed.FS

// BuildRoot is the directory inside Build holding build.ps1.
const BuildRoot = "ubuntu-2404"
