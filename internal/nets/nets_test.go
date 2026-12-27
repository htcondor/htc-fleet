package nets

import "testing"

func TestParse(t *testing.T) {
	got, err := Parse("10.1.2.3/8,,192.168.1.1,2001:db8::1/32")
	if err != nil || len(got) != 3 || got[0].String() != "10.0.0.0/8" || got[1].String() != "192.168.1.1/32" || got[2].String() != "2001:db8::/32" {
		t.Errorf("%v %v", got, err)
	}
	for _, bad := range []string{"10.0.0.0/255.0.0.0", "10.0.0.0/08", "fe80::1%eth0", "::ffff:10.0.0.1", "10.0.0.0/33", "x", " 10.0.0.1"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}
