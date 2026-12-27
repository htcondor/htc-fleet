package ownerprobe

import (
	"math"
	"math/big"
	"strconv"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// kind is what a value of the watcher's report is.
type kind int

const (
	undefined kind = iota
	boolean
	whole
	decimal
)

// A value is one of the watcher's report: undefined, True or False, a whole
// number or a decimal number. Whatever the name, any of them may be given.
type value struct {
	kind kind
	n    int64 // a whole number, or 1 for True
	f    float64
}

func boolValue(b bool) value {
	if b {
		return value{kind: boolean, n: 1}
	}
	return value{kind: boolean}
}

func wholeValue(n int64) value     { return value{kind: whole, n: n} }
func decimalValue(f float64) value { return value{kind: decimal, f: f} }

func (v value) defined() bool { return v.kind != undefined }

// truth is whether v counts as yes: True, or a number other than zero.
func (v value) truth() bool {
	switch v.kind {
	case boolean, whole:
		return v.n != 0
	case decimal:
		return v.f != 0
	}
	return false
}

// String is v as the report and the reasons write it.
func (v value) String() string {
	switch v.kind {
	case boolean:
		if v.n != 0 {
			return "True"
		}
		return "False"
	case whole:
		return strconv.FormatInt(v.n, 10)
	case decimal:
		return htcep.FormatFloat(v.f)
	}
	return "undefined"
}

// float is v as a decimal number.
func (v value) float() float64 {
	if v.kind == decimal {
		return v.f
	}
	return float64(v.n)
}

// cmp compares a defined v with a whole number exactly: -1, 0 or 1. A
// decimal that is not a number is none of them, and gives 2.
func (v value) cmp(n int64) int {
	if v.kind != decimal {
		switch {
		case v.n < n:
			return -1
		case v.n > n:
			return 1
		}
		return 0
	}
	if math.IsNaN(v.f) {
		return 2
	}
	return new(big.Float).SetFloat64(v.f).Cmp(new(big.Float).SetInt64(n))
}

// less is v < n, and atMost is v <= n.
func (v value) less(n int64) bool   { return v.cmp(n) == -1 }
func (v value) atMost(n int64) bool { c := v.cmp(n); return c == -1 || c == 0 }

// above is v > f.
func (v value) above(f float64) bool {
	if v.kind == decimal {
		return v.f > f
	}
	if math.IsNaN(f) {
		return false
	}
	return new(big.Float).SetInt64(v.n).Cmp(new(big.Float).SetFloat64(f)) > 0
}

// minutes is v whole minutes, rounded down, in seconds: a whole number from
// a whole number or True or False, else a decimal.
func (v value) minutes() value {
	if v.kind == decimal {
		return decimalValue(floorDivFloat(v.f, 60))
	}
	return wholeValue(floorDiv(v.n, 60))
}

// tenths is v with one decimal place.
func (v value) tenths() string {
	f := v.float()
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	return strconv.FormatFloat(f, 'f', 1, 64)
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// floorDivFloat is a / b rounded down, exactly: a/b itself may round up to a
// whole number that the exact quotient is below.
func floorDivFloat(a, b float64) float64 {
	mod := math.Mod(a, b)
	div := (a - mod) / b
	if mod != 0 && (b < 0) != (mod < 0) {
		div--
	}
	if div == 0 {
		return math.Copysign(0, a/b)
	}
	floor := math.Floor(div)
	if div-floor > 0.5 {
		floor++
	}
	return floor
}
