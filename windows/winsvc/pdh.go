//go:build windows

package winsvc

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

// Performance Data Helper, for Windows' GPU counters.
var (
	pdh = windows.NewLazySystemDLL("pdh.dll")

	procPdhOpenQueryW                = pdh.NewProc("PdhOpenQueryW")
	procPdhAddEnglishCounterW        = pdh.NewProc("PdhAddEnglishCounterW")
	procPdhCollectQueryData          = pdh.NewProc("PdhCollectQueryData")
	procPdhGetFormattedCounterArrayW = pdh.NewProc("PdhGetFormattedCounterArrayW")
	procPdhCloseQuery                = pdh.NewProc("PdhCloseQuery")
)

const (
	pdhFmtDouble         = 0x00000200
	pdhFmtNoCap100       = 0x00008000
	pdhMoreData          = 0x800007D2
	pdhNoData            = 0x800007D5
	pdhCStatusNoInstance = 0x800007D1
	pdhCStatusValidData  = 0
	pdhCStatusNewData    = 1
)

// pdhError is a PDH_STATUS.
type pdhError uint32

func (e pdhError) Error() string { return fmt.Sprintf("PDH status %#x", uint32(e)) }

// status is a call's PDH_STATUS, a 32-bit LONG.
func status(r1 uintptr) pdhError { return pdhError(uint32(r1)) } //nolint:gosec // PDH_STATUS is 32 bits

// pdhQuery is an open PDH query.
type pdhQuery struct {
	h        uintptr
	counters []uintptr
}

// openPDH opens a query of counters, by their English paths.
func openPDH(paths ...string) (*pdhQuery, error) {
	q := &pdhQuery{}
	if r1, _, _ := procPdhOpenQueryW.Call(0, 0, uintptr(unsafe.Pointer(&q.h))); status(r1) != 0 {
		return nil, fmt.Errorf("PdhOpenQuery: %w", status(r1))
	}
	for _, p := range paths {
		path, err := windows.UTF16PtrFromString(p)
		if err != nil {
			q.close()
			return nil, err
		}
		var c uintptr
		if r1, _, _ := procPdhAddEnglishCounterW.Call(q.h, uintptr(unsafe.Pointer(path)), 0, uintptr(unsafe.Pointer(&c))); status(r1) != 0 {
			q.close()
			return nil, fmt.Errorf("%s: %w", p, status(r1))
		}
		q.counters = append(q.counters, c)
	}
	return q, nil
}

func (q *pdhQuery) close() {
	if q.h != 0 {
		_, _, _ = procPdhCloseQuery.Call(q.h)
		q.h = 0
	}
}

// collect takes a sample of every counter.
func (q *pdhQuery) collect() error {
	if r1, _, _ := procPdhCollectQueryData.Call(q.h); status(r1) != 0 && status(r1) != pdhNoData {
		return fmt.Errorf("PdhCollectQueryData: %w", status(r1))
	}
	return nil
}

// pdhItem is PDH_FMT_COUNTERVALUE_ITEM_W with a double.
type pdhItem struct {
	Name    *uint16
	CStatus uint32
	_       uint32
	Value   float64
}

// values are a counter's instances from the last two samples, as doubles
// that may pass 100. Instances without a valid value are left out; a
// counter without instances has none.
func (q *pdhQuery) values(i int) ([]wsl.CounterValue, error) {
	for {
		var size, n uint32
		r1, _, _ := procPdhGetFormattedCounterArrayW.Call(q.counters[i], pdhFmtDouble|pdhFmtNoCap100,
			uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&n)), 0)
		switch st := status(r1); st {
		case pdhMoreData:
		case 0, pdhNoData, pdhCStatusNoInstance:
			return nil, nil
		default:
			return nil, fmt.Errorf("PdhGetFormattedCounterArray: %w", st)
		}
		buf := make([]uint64, (size+7)/8+1)
		r1, _, _ = procPdhGetFormattedCounterArrayW.Call(q.counters[i], pdhFmtDouble|pdhFmtNoCap100,
			uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&buf[0])))
		if st := status(r1); st == pdhMoreData { // instances came between the calls
			continue
		} else if st != 0 {
			return nil, fmt.Errorf("PdhGetFormattedCounterArray: %w", st)
		}
		items := unsafe.Slice((*pdhItem)(unsafe.Pointer(&buf[0])), n)
		out := make([]wsl.CounterValue, 0, n)
		for _, it := range items {
			if it.CStatus == pdhCStatusValidData || it.CStatus == pdhCStatusNewData {
				out = append(out, wsl.CounterValue{Instance: windows.UTF16PtrToString(it.Name), Value: it.Value})
			}
		}
		runtime.KeepAlive(buf)
		return out, nil
	}
}
