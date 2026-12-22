// Package secret stores the host token. On Windows it is sealed with DPAPI
// in the machine scope and the file is ACL'd to SYSTEM, Administrators and
// the service account by its directory; elsewhere (dev) it is a 0600 file.
package secret

import (
	"os"
	"path/filepath"
	"strings"
)

// Path is the token file under the agent directory.
func Path(dir string) string { return filepath.Join(dir, "host-token.bin") }

// Save seals and writes the token.
func Save(dir, token string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	b, err := protect([]byte(token))
	if err != nil {
		return err
	}
	return os.WriteFile(Path(dir), b, 0o600)
}

// Load reads and unseals the token.
func Load(dir string) (string, error) {
	b, err := os.ReadFile(Path(dir))
	if err != nil {
		return "", err
	}
	p, err := unprotect(b)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(p)), nil
}
