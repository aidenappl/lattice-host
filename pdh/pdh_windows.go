//go:build windows

package pdh

import (
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modpdh                          = windows.NewLazySystemDLL("pdh.dll")
	procPdhOpenQueryW               = modpdh.NewProc("PdhOpenQueryW")
	procPdhAddEnglishCounterW       = modpdh.NewProc("PdhAddEnglishCounterW")
	procPdhCollectQueryData         = modpdh.NewProc("PdhCollectQueryData")
	procPdhGetFormattedCounterArray = modpdh.NewProc("PdhGetFormattedCounterArrayW")
	procPdhCloseQuery               = modpdh.NewProc("PdhCloseQuery")
)

const (
	pdhFmtDouble    = 0x00000200
	pdhFmtNoCap100  = 0x00008000
	pdhMoreData     = 0x800007D2
	pdhNoData       = 0x800007D5
	pdhInvalidData  = 0xC0000BC6
	pdhCstatusValid = 0x00000000
	pdhCstatusNew   = 0x00000001
)

// fmtItem is PDH_FMT_COUNTERVALUE_ITEM_DOUBLE on amd64: name pointer, then
// PDH_FMT_COUNTERVALUE {CStatus uint32, (pad), double}.
type fmtItem struct {
	name    *uint16
	cstatus uint32
	_       uint32
	value   float64
}

type query struct {
	h        windows.Handle
	counters map[string]windows.Handle
}

// Open adds every path to one query. Paths a host lacks (no Hyper-V role,
// say) are skipped, not fatal.
func Open(paths []string) (Sampler, error) {
	q := &query{counters: map[string]windows.Handle{}}
	if r, _, _ := procPdhOpenQueryW.Call(0, 0, uintptr(unsafe.Pointer(&q.h))); r != 0 {
		return nil, fmt.Errorf("PdhOpenQuery: 0x%x", r)
	}
	for _, p := range paths {
		pp, err := windows.UTF16PtrFromString(p)
		if err != nil {
			continue
		}
		var c windows.Handle
		if r, _, _ := procPdhAddEnglishCounterW.Call(uintptr(q.h), uintptr(unsafe.Pointer(pp)), 0, uintptr(unsafe.Pointer(&c))); r == 0 {
			q.counters[p] = c
		}
	}
	// Prime rate counters.
	procPdhCollectQueryData.Call(uintptr(q.h))
	return q, nil
}

func (q *query) Collect() (Sample, error) {
	if r, _, _ := procPdhCollectQueryData.Call(uintptr(q.h)); r != 0 && r != pdhNoData {
		return nil, fmt.Errorf("PdhCollectQueryData: 0x%x", r)
	}
	out := Sample{}
	for path, c := range q.counters {
		vals, err := readArray(c)
		if err != nil || len(vals) == 0 {
			continue
		}
		if !strings.Contains(path, "*") {
			// A fixed instance, e.g. (_Total): one value, keyed "".
			for _, v := range vals {
				vals = map[string]float64{"": v}
				break
			}
		}
		out[path] = vals
	}
	return out, nil
}

func readArray(c windows.Handle) (map[string]float64, error) {
	var size, count uint32
	r, _, _ := procPdhGetFormattedCounterArray.Call(uintptr(c), pdhFmtDouble|pdhFmtNoCap100,
		uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), 0)
	if r != pdhMoreData {
		if r == pdhInvalidData || r == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("PdhGetFormattedCounterArray size: 0x%x", r)
	}
	buf := make([]byte, size)
	r, _, _ = procPdhGetFormattedCounterArray.Call(uintptr(c), pdhFmtDouble|pdhFmtNoCap100,
		uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(&buf[0])))
	if r != 0 {
		return nil, fmt.Errorf("PdhGetFormattedCounterArray: 0x%x", r)
	}
	items := unsafe.Slice((*fmtItem)(unsafe.Pointer(&buf[0])), count)
	vals := make(map[string]float64, count)
	for _, it := range items {
		if it.cstatus != pdhCstatusValid && it.cstatus != pdhCstatusNew {
			continue
		}
		name := windows.UTF16PtrToString(it.name)
		vals[name] = it.value
	}
	return vals, nil
}

func (q *query) Close() error {
	procPdhCloseQuery.Call(uintptr(q.h))
	return nil
}
