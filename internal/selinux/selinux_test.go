package selinux

import (
	"errors"
	"fmt"
	"syscall"
	"testing"
)

func TestTypeOf(t *testing.T) {
	for in, want := range map[string]string{
		"system_u:system_r:init_t:s0\x00":                       "init_t",
		"system_u:system_r:unconfined_service_t:s0\n":           "unconfined_service_t",
		"unconfined_u:unconfined_r:unconfined_t:s0-s0:c0.c1023": "unconfined_t",
		"system_u:object_r:bin_t:s0":                            "bin_t",
		"unconfined":                                            "", // AppArmor's
		"":                                                      "",
	} {
		if got := typeOf(in); got != want {
			t.Errorf("typeOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// Only an error that is EACCES can be SELinux's; others pass as they are.
func TestExplainLeavesOtherErrors(t *testing.T) {
	other := fmt.Errorf("dial: %w", syscall.ECONNREFUSED)
	if got := Explain(other); got.Error() != other.Error() {
		t.Errorf("%v", got)
	}
	if Explain(nil) != nil {
		t.Error("nil")
	}
	denied := fmt.Errorf("dial unix /run/docker.sock: %w", syscall.EACCES)
	if got := Explain(denied); !errors.Is(got, syscall.EACCES) {
		t.Errorf("%v no longer is EACCES", got)
	}
}
