package releases

import (
	"slices"
	"strings"
	"testing"
)

func TestFloatsAsPythonWritesThem(t *testing.T) {
	for f, want := range map[float64]string{
		1.5: "1.5", 1e20: "1e+20", 1e16: "1e+16", 1e15: "1000000000000000.0", 0.0001: "0.0001", 0.00001: "1e-05",
		123456789.125: "123456789.125", -2.5e-7: "-2.5e-07", 0.1: "0.1", 5e-324: "5e-324",
	} {
		if got := floatRepr(f); got != want {
			t.Errorf("%v: %s, want %s", f, got, want)
		}
	}
}

func TestStringsAsPythonWritesThem(t *testing.T) {
	for _, c := range []struct{ s, repr, json string }{
		{"a", `'a'`, `"a"`},
		{"it's", `"it's"`, `"it's"`},
		{`say "x" it's`, `'say "x" it\'s'`, `"say \"x\" it's"`},
		{"tab\t\x01\x7f é \u200b \U0001F600 \u0085", `'tab\t\x01\x7f é \u200b 😀 \x85'`, `"tab\t\u0001\u007f \u00e9 \u200b \ud83d\ude00 \u0085"`},
	} {
		if got := strRepr(c.s); got != c.repr {
			t.Errorf("repr %q: %s, want %s", c.s, got, c.repr)
		}
		if got := string(Compact(c.s)); got != c.json {
			t.Errorf("json %q: %s, want %s", c.s, got, c.json)
		}
	}
}

func TestLinesAsPythonSplitsThem(t *testing.T) {
	got := splitLines("a\nb\r\nc\rd\ve\x1cf\u2028g\n")
	if want := []string{"a", "b", "c", "d", "e", "f", "g"}; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
	if got := splitLines(""); len(got) != 0 {
		t.Errorf("%q", got)
	}
}

// TestJSONKeepsItsOrder: what is read is written as it was, indented by two.
func TestJSONKeepsItsOrder(t *testing.T) {
	in := "{\n  \"z\": 1,\n  \"a\": [\n    true,\n    null,\n    {}\n  ],\n  \"m\": [],\n  \"f\": 1e+20,\n  \"n\": -0\n}"
	v, err := Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(Indented(v)); got != strings.Replace(in, "-0", "0", 1) {
		t.Errorf("%s", got)
	}
	if got := string(Compact(v)); got != `{"z":1,"a":[true,null,{}],"m":[],"f":1e+20,"n":0}` {
		t.Errorf("%s", got)
	}
	if _, err := Parse([]byte(`{} x`)); err == nil {
		t.Error("extra data is read")
	}
}

func TestVariablesAsConfigParserReadsThem(t *testing.T) {
	v, err := Variables("# comment\n[DEFAULT]\nreload : true\n\n[A]\ntype = int\ndefault=(0x1_0 + 2) * $(Minute) # min\n" +
		"range = +60 , 86_400\ndescription = one\n  two: three\n# ends it\n  [B]\ntype=string\nvalues=x,y\nreload=false\n")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"A":{"type":"int","description":"one\ntwo: three","min":60,"max":86400,"reload":true,"default":"1080"},` +
		`"B":{"type":"enum","description":"","enum":["x","y"]}}`
	if got := string(Compact(v)); got != want {
		t.Errorf("%s", got)
	}
	for _, text := range []string{
		"[A]\ntype=int\ntype=int\n", "[A]\n[A]\n", "type=int\n", "[A]\nnovalue\n", "[A]\ntype=int\nbogus=1\n",
		"[A]\ntype=int\nvalues=a\n", "[A]\ntype=string\nreload=yes\n", "[A]\ntype=int\ndefault=1.5\n", "[A]\ndefault=1\n",
	} {
		if _, err := Variables(text); err == nil {
			t.Errorf("%q is read", text)
		}
	}
}

func TestTheDiffPairsLinesAsDifflib(t *testing.T) {
	a := strings.Split("a b c d e f g", " ")
	b := strings.Split("a x c d f g h", " ")
	want := []string{"@@", "-b", "+x", "@@", "-e", "@@", "+h"}
	if got := unifiedLines(a, b, 0); !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
	if got := unifiedLines(a, a, 0); len(got) != 0 {
		t.Errorf("%q", got)
	}
}
