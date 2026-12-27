package releases

import (
	"errors"
	"slices"
)

// apptainerCalls are the system calls that Apptainer makes to set up a job
// unprivileged.
var apptainerCalls = []any{"clone", "clone3", "mount", "pivot_root", "setns", "umount2", "unshare"}

// Seccomp is Docker's default seccomp profile, given as JSON, plus the calls
// Apptainer makes to set up a job unprivileged, as one line of JSON.
func Seccomp(docker []byte) ([]byte, error) {
	v, err := Parse(docker)
	if err != nil {
		return nil, err
	}
	profile, ok := v.(*Object)
	if !ok {
		return nil, errors.New("the profile is not an object")
	}
	calls, ok := mustGet(profile, "syscalls").([]any)
	if !ok {
		return nil, errors.New("the profile has no list of syscalls")
	}
	clone3 := []any{"clone3"}
	kept := slices.DeleteFunc(slices.Clone(calls), func(s any) bool {
		o, ok := s.(*Object)
		return ok && equal(mustGet(o, "names"), clone3) && equal(mustGet(o, "action"), "SCMP_ACT_ERRNO")
	})
	profile.Set("syscalls", append(kept, NewObject("names", slices.Clone(apptainerCalls), "action", "SCMP_ACT_ALLOW")))
	return append(Compact(profile), '\n'), nil
}
