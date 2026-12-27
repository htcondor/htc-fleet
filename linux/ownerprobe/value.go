package ownerprobe

import (
	"math"
	"strconv"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// A value is one of the watcher's report: as the report writes it, and as a
// number, True being 1 and False 0. The empty value is undefined.
type value struct {
	text string
	f    float64
}

func boolValue(b bool) value {
	if b {
		return value{"True", 1}
	}
	return value{"False", 0}
}

func wholeValue(n int64) value     { return value{strconv.FormatInt(n, 10), float64(n)} }
func decimalValue(f float64) value { return value{htcep.FormatFloat(f), f} }

func (v value) defined() bool { return v.text != "" }

// truth is whether v counts as yes: True, or a number other than zero.
func (v value) truth() bool { return v.f != 0 }

// String is v as the report and the reasons write it.
func (v value) String() string {
	if v.text == "" {
		return "undefined"
	}
	return v.text
}

// less is v < n, atMost is v <= n, and above is v > n.
func (v value) less(n int64) bool    { return v.f < float64(n) }
func (v value) atMost(n int64) bool  { return v.f <= float64(n) }
func (v value) above(n float64) bool { return v.f > n }

// minutes is v, in seconds, in whole minutes rounded down.
func (v value) minutes() int64 { return int64(math.Floor(v.f / 60)) }

// tenths is v with one decimal place.
func (v value) tenths() string { return strconv.FormatFloat(v.f, 'f', 1, 64) }
