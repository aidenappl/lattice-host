// Package pdh samples Windows performance counters (PDH) natively, so the
// 15 s metrics loop never starts PowerShell. Counters are added by English
// path and read as wildcard arrays.
package pdh

import "errors"

// Sample is one collection: counter path -> instance name -> value. A
// counter with no wildcard has a single instance named "".
type Sample map[string]map[string]float64

// Sampler is a long-lived PDH query. Rate counters need two collections, so
// the first Collect after Open returns them empty.
type Sampler interface {
	Collect() (Sample, error)
	Close() error
}

// ErrUnsupported is returned off Windows.
var ErrUnsupported = errors.New("pdh: only available on Windows")

// Get returns one instance's value (0 when missing).
func (s Sample) Get(path, instance string) float64 { return s[path][instance] }

// Fake replays samples in order, repeating the last one.
type Fake struct {
	Samples []Sample
	n       int
}

func (f *Fake) Collect() (Sample, error) {
	if len(f.Samples) == 0 {
		return Sample{}, nil
	}
	s := f.Samples[min(f.n, len(f.Samples)-1)]
	f.n++
	return s, nil
}

func (f *Fake) Close() error { return nil }
