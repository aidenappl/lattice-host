//go:build !windows

package pdh

// Open fails off Windows; metrics then report only what PowerShell gives.
func Open([]string) (Sampler, error) { return nil, ErrUnsupported }
