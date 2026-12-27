package htcep

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("a\nb\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := Read(path); got != "a\nb\n" || !ok {
		t.Errorf("%q, %v", got, ok)
	}
	if _, ok := Read(path + ".missing"); ok {
		t.Error("read a file that is not there")
	}
}

func TestSplitLines(t *testing.T) {
	for s, want := range map[string][]string{
		"":       nil,
		"a":      {"a"},
		"a\n":    {"a"},
		"\n":     {""},
		"a\r\nb": {"a", "b"},
		"a\n\nb": {"a", "", "b"},
	} {
		if got := SplitLines(s); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %q, want %q", s, got, want)
		}
	}
}

func TestParseNumbers(t *testing.T) {
	if n, ok := ParseInt(" 900\n"); !ok || n != 900 {
		t.Error(n, ok)
	}
	if _, ok := ParseInt("1.5"); ok {
		t.Error("1.5 is whole")
	}
	if f, ok := ParseFloat(" 1e999 "); !ok || !math.IsInf(f, 1) {
		t.Error(f, ok)
	}
	if _, ok := ParseFloat("soon"); ok {
		t.Error("soon is a number")
	}
}

func TestFormatFloat(t *testing.T) {
	for f, want := range map[float64]string{0: "0.0", 1: "1.0", 0.25: "0.25", 1e16: "1e+16", 1e-4: "0.0001",
		1.5e-5: "1.5e-05", -2.5: "-2.5", math.Inf(1): "inf"} {
		if got := FormatFloat(f); got != want {
			t.Errorf("%v: %q, want %q", f, got, want)
		}
	}
}

func TestParseNetwork(t *testing.T) {
	for s, want := range map[string]string{"10.0.0.5": "10.0.0.5/32", "10.1.2.3/8": "10.0.0.0/8", "fd00::1/64": "fd00::/64"} {
		if got, err := ParseNetwork(s); err != nil || got.String() != want {
			t.Errorf("%s: %v, %v", s, got, err)
		}
	}
	for _, s := range []string{"", "ten", "10.0.0.0/33", "10.0.0.0/255.0.0.0", "010.0.0.1", "fe80::1%eth0"} {
		if got, err := ParseNetwork(s); err == nil {
			t.Errorf("%q: %v", s, got)
		}
	}
	nets, err := Nets("10.0.0.0/8,,192.168.1.1")
	if err != nil || len(nets) != 2 {
		t.Error(nets, err)
	}
}
