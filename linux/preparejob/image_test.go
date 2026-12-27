package preparejob

import "testing"

func TestTheFileOfAnImage(t *testing.T) {
	for url, want := range map[string]string{
		"x.sif":                        "x.sif",
		"osdf:///chtc/x.sif":           "x.sif",
		"https://h.org/a/x.sif?t=1#f":  "x.sif",
		"pelican://[::1]:8443/x.sif":   "x.sif",
		"C:x":                          "x",
		"https://h/dir/imag\u00e9.sif": "imag\u00e9.sif",
		"a b.sif":                      "a b.sif",
		"https://h/a%20b.sif":          "a%20b.sif",
	} {
		if got := imageFile(url); got != want {
			t.Errorf("%q: %q", url, got)
		}
	}
}
