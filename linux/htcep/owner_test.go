package htcep

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestReadText(t *testing.T) {
	dir := t.TempDir()
	for name, c := range map[string]struct {
		data string
		want string
		ok   bool
	}{
		"plain":   {"a\nb\n", "a\nb\n", true},
		"windows": {"a\r\nb\rc\n", "a\nb\nc\n", true},
		"binary":  {"a\xffb", "", false},
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(c.data), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, ok := ReadText(path); got != c.want || ok != c.ok {
			t.Errorf("%s: %q, %v", name, got, ok)
		}
	}
	if _, ok := ReadText(filepath.Join(dir, "missing")); ok {
		t.Error("read a file that is not there")
	}
}

func TestSplitLines(t *testing.T) {
	for s, want := range map[string][]string{
		"":                  nil,
		"a":                 {"a"},
		"a\n":               {"a"},
		"\n":                {""},
		"a\r\nb\rc\vd\x1ce": {"a", "b", "c", "d", "e"},
		"a\u2028b\u0085":    {"a", "b"},
		"a\n\nb":            {"a", "", "b"},
	} {
		if got := SplitLines(s); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %q, want %q", s, got, want)
		}
	}
}

func TestParseInt(t *testing.T) {
	for _, c := range []struct {
		s    string
		want int64
	}{{"900", 900}, {" 900\n", 900}, {"+5", 5}, {"-5", -5}, {"9_00", 900}, {"007", 7}} {
		if got, ok := ParseInt(c.s); !ok || got != c.want {
			t.Errorf("%q: %d, %v", c.s, got, ok)
		}
	}
	for _, s := range []string{"", "x", "1.5", "9__00", "_9", "9_", "+-5", "\x1c5", "99999999999999999999"} {
		if got, ok := ParseInt(s); ok {
			t.Errorf("%q: %d", s, got)
		}
	}
}

func TestParseFloat(t *testing.T) {
	for _, c := range []struct {
		s    string
		want float64
	}{{"1.5", 1.5}, {" 2 ", 2}, {"1e3", 1000}, {".5", 0.5}, {"5.", 5}, {"1_0.2_5", 10.25}, {"-inf", math.Inf(-1)},
		{"Infinity", math.Inf(1)}, {"1e999", math.Inf(1)}} {
		if got, ok := ParseFloat(c.s); !ok || got != c.want {
			t.Errorf("%q: %v, %v", c.s, got, ok)
		}
	}
	if got, ok := ParseFloat("NaN"); !ok || !math.IsNaN(got) {
		t.Errorf("NaN: %v, %v", got, ok)
	}
	for _, s := range []string{"", ".", "e5", "0x10", "1_.5", "1e", "1.2.3", "soon", "--1"} {
		if got, ok := ParseFloat(s); ok {
			t.Errorf("%q: %v", s, got)
		}
	}
}

func TestFormatFloat(t *testing.T) {
	for f, want := range map[float64]string{0: "0.0", 1: "1.0", 0.25: "0.25", 0.30000000000000004: "0.30000000000000004", 1e16: "1e+16",
		9999999999999998: "9999999999999998.0", 1e-4: "0.0001", 1.5e-5: "1.5e-05", -2.5: "-2.5", math.Inf(1): "inf"} {
		if got := FormatFloat(f); got != want {
			t.Errorf("%v: %q, want %q", f, got, want)
		}
	}
}
