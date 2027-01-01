package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/macmini/sandbox"
)

// dyldCheck is the admin command with which check finds out whether DYLD_
// variables reach this program.
const dyldCheck = "dyld-check"

const usage = "usage: htc-seatbelt-admin profile|check"

// runAdmin runs an admin command and returns the exit code.
func runAdmin(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	switch args[0] {
	case dyldCheck:
		for _, e := range os.Environ() {
			if strings.HasPrefix(e, "DYLD_") {
				fmt.Println("seen", e)
				return 1
			}
		}
		fmt.Println("pruned")
		return 0
	case "profile", "check":
	default:
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	os.Clearenv()
	_ = os.Setenv("PATH", safePath)
	program, err := self()
	if err != nil {
		fmt.Fprintln(os.Stderr, "htc-seatbelt:", err)
		return 1
	}
	s, err := loadSettings(program)
	if args[0] == "profile" {
		if err != nil {
			fmt.Fprintln(os.Stderr, "htc-seatbelt:", err)
			return 1
		}
		text, _, err := boxOf(s, filepath.Join(s.Execute, "dir_0")).Profile()
		if err != nil {
			fmt.Fprintln(os.Stderr, "htc-seatbelt:", err)
			return 1
		}
		fmt.Print(text)
		return 0
	}
	problems := check(program, s, err)
	for _, p := range problems {
		fmt.Println("problem:", p)
	}
	if len(problems) > 0 {
		return 1
	}
	fmt.Println("ok")
	return 0
}

// boxOf is the sandbox of a job in dir.
func boxOf(s *settings, dir string) sandbox.Options {
	box := sandbox.Options{Dir: dir, Software: s.Software, GPU: s.GPU, Semaphores: s.Semaphores}
	switch s.Network {
	case networkProxy:
		box.Proxy = s.ProxyPort
	case networkFull:
		box.Network = true
	}
	return box
}

// check lists what keeps jobs from running, or from running confined.
func check(program string, s *settings, loadErr error) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if benchBuild {
		add("this htc-seatbelt is built for tests")
	}
	if err := sandbox.Available(); err != nil {
		add("%v", err)
	}
	if err := hardened(program); err != nil {
		add("%v", err)
	}
	if loadErr != nil {
		for line := range strings.Lines(loadErr.Error()) {
			add("%s", strings.TrimSpace(line))
		}
		return problems
	}
	if info, err := os.Stat(s.Execute); err != nil || !info.IsDir() {
		add("EXECUTE = %s is not a directory", s.Execute)
	}
	for _, dir := range s.Software {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			add("SEATBELT_SOFTWARE: %s is not a directory", dir)
		}
	}
	if w, err := filepath.EvalSymlinks(s.Wrapper); err != nil || w != program {
		add("USER_JOB_WRAPPER = %q, not %s", s.Wrapper, program)
	}
	if _, _, err := boxOf(s, filepath.Join(s.Execute, "dir_0")).Profile(); err != nil {
		add("%v", err)
	}
	if len(s.Users) == 0 {
		add("no SLOT<N>_USER is set: each slot needs an account of its own")
	}
	slots := map[string]string{}
	names := make([]string, 0, len(s.Users))
	for k := range s.Users {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, slot := range names {
		name := s.Users[slot]
		if other, ok := slots[name]; ok {
			add("%s and %s are both %s: each slot needs an account of its own", other, slot, name)
		}
		slots[name] = slot
		u, err := user.Lookup(name)
		if err != nil {
			add("%s = %s: %v", slot, name, err)
			continue
		}
		var uid int
		_, _ = fmt.Sscan(u.Uid, &uid)
		a := account{uid: uid, name: name, condorUID: s.CondorUID, nobodyUID: -1}
		if n, err := user.Lookup("nobody"); err == nil {
			_, _ = fmt.Sscan(n.Uid, &a.nobodyUID)
		}
		if a.condorUID < 0 {
			if c, err := user.Lookup("condor"); err == nil {
				_, _ = fmt.Sscan(c.Uid, &a.condorUID)
			}
		}
		if err := refuse(s, a, s.Owners); err != nil {
			add("%s = %s: %v", slot, name, err)
		}
	}
	return problems
}

// hardened says whether a job's DYLD_ variables are kept out of program, as
// the hardened runtime does. It runs program with a library to insert that
// does not exist: dyld stops a program that it lets the variable reach, and
// removes the variable for one that it keeps it from.
func hardened(program string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, dyldCheck) //nolint:gosec // this program
	cmd.Args[0] = adminName
	cmd.Env = []string{"PATH=" + safePath, "DYLD_INSERT_LIBRARIES=/nonexistent/htc-seatbelt-check.dylib", "DYLD_LIBRARY_PATH=/nonexistent"}
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "pruned" {
		return fmt.Errorf("a job's DYLD_ variables reach %s: sign it with the hardened runtime (codesign -o runtime), "+
			"with System Integrity Protection on (%v: %s)", program, err, strings.Join(strings.Fields(string(out)), " "))
	}
	return nil
}
