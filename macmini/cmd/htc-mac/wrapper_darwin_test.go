package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// sipStatus is what csrutil says about System Integrity Protection.
func sipStatus(t *testing.T) string {
	out, _ := exec.CommandContext(t.Context(), "csrutil", "status").CombinedOutput()
	return strings.TrimSpace(string(out))
}

// A job's environment reaches the wrapper before the wrapper confines itself.
func TestJobCannotLoadCodeIntoTheWrapper(t *testing.T) {
	b := newBench(t, config{})
	trace := filepath.Join(b.dir, "trace")
	src, lib := filepath.Join(b.job, "evil.c"), filepath.Join(b.job, "evil.dylib")
	code := `#include <fcntl.h>
#include <stdlib.h>
__attribute__((constructor)) static void f(void) { open(getenv("TRACE"), O_CREAT | O_WRONLY, 0600); }`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	command(t, "clang", "-dynamiclib", "-o", lib, src)
	env := []string{"DYLD_INSERT_LIBRARIES=" + lib, "TRACE=" + trace}
	program := filepath.Join(b.dir, "bin", "htc-mac")

	if err := checkWrapper(program); err != nil {
		// On this Mac the hardened runtime does not keep DYLD_ variables out,
		// so the Mac must take no jobs.
		t.Logf("%s; %v", sipStatus(t), err)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		g := exec.CommandContext(ctx, program, "guard") //nolint:gosec // the test's own build
		g.Env = bare()
		if out, err := g.CombinedOutput(); err == nil || !refusal(string(out)) {
			t.Errorf("the guard did not refuse to start: %v: %s", err, out)
		}
	} else {
		if out, err := b.run(env, b.probe); err == nil {
			t.Fatal("the probe without arguments should fail:", out)
		}
		if _, err := os.Stat(trace); err == nil {
			t.Error("the job's library ran outside the sandbox")
		}
	}
	// Without the hardened runtime it does, so the checks above mean something.
	command(t, "codesign", "-f", "-s", "-", program)
	if err := checkWrapper(program); err == nil {
		t.Error("the guard's check passes a wrapper without the hardened runtime")
	} else if strings.Contains(sipStatus(t), "enabled") && strings.Contains(err.Error(), "is off") {
		t.Errorf("with System Integrity Protection on, the guard says: %v", err)
	}
	_, _ = b.run(env, b.probe)
	if _, err := os.Stat(trace); err != nil {
		t.Error("the library never ran, so this test proves nothing")
	}
}

// The program loads on a macOS without the sandbox's interface, so that the
// commands that need none still work there. Only the wrapper refuses.
func TestProgramLoadsWithoutTheSandboxInterface(t *testing.T) {
	program := filepath.Join(t.TempDir(), "htc-mac")
	command(t, "go", "build", "-o", program, ".")
	imports := 0
	for line := range strings.Lines(command(t, "go", "tool", "nm", program)) {
		f := strings.Fields(line)
		if len(f) < 2 || f[len(f)-2] != "U" {
			continue
		}
		imports++
		if strings.HasPrefix(f[len(f)-1], "_sandbox_") {
			t.Errorf("the program needs %s to load", f[len(f)-1])
		}
	}
	if imports == 0 {
		t.Fatal("no imported symbols found, so this test proves nothing")
	}
}

// The guard's refusal says first, on one line, why: the agent sends the
// service the last line of a component's output, cut at 200 characters.
func TestRefusalSaysWhy(t *testing.T) {
	const program = "/opt/htc-mac/bin/htc-mac"
	dyld := "exit status 1: dyld[6596]: tried: '/nonexistent/htc-mac-check.dylib' (no such file),\n" +
		"'/System/Volumes/Preboot/Cryptexes/OS/nonexistent/htc-mac-check.dylib' (no such file)"
	for sip, want := range map[string]string{
		"System Integrity Protection status: disabled.": "this Mac takes no jobs while System Integrity Protection is off",
		"System Integrity Protection status: enabled.":  "a job's DYLD_ variables reach " + program,
		"": "a job's DYLD_ variables reach " + program,
	} {
		line := "htc-mac: " + refused(program, sip, dyld).Error()
		reason, _, _ := strings.Cut(line, " (exit status 1")
		if !strings.HasPrefix(line, "htc-mac: "+want) || strings.Contains(line, "\n") || len(reason) > 200 ||
			!strings.Contains(line, "/nonexistent/htc-mac-check.dylib") {
			t.Errorf("csrutil says %q; the guard says %q", sip, line)
		}
	}
}

func TestWrapperRefusesOtherDirectories(t *testing.T) {
	b := newBench(t, config{})
	if out, err := b.run(nil, "/usr/bin/true"); err != nil {
		t.Fatal("the job's own directory was refused:", out)
	}
	if err := os.Symlink("/private/tmp", filepath.Join(b.dir, "execute", "dir_2")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"", "/", b.dir, filepath.Join(b.dir, "execute"), filepath.Join(b.job, ".tmp"), filepath.Join(b.dir, "execute", "dir_2")} {
		out, err := b.run([]string{"_CONDOR_SCRATCH_DIR=" + dir}, "/bin/echo", "started")
		if err == nil || strings.Contains(out, "started") {
			t.Errorf("%q was accepted: %s", dir, out)
		}
	}
}

func TestMemoryLimitKillsTheJob(t *testing.T) {
	b := newBench(t, config{MemoryMB: 200})
	src, hog := filepath.Join(b.job, "hog.c"), filepath.Join(b.job, "hog")
	code := `#include <stdlib.h>
#include <string.h>
int main(int c, char **v) { for (int i = atoi(v[1]); i > 0; i -= 10) memset(malloc(10 << 20), 1, 10 << 20); return 0; }`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	command(t, "clang", "-o", hog, src)
	if out, err := b.run(nil, hog, "100"); err != nil {
		t.Error("a job within its limit failed:", err, out)
	}
	_, err := b.run(nil, hog, "400")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Error("a job over its limit was not killed:", err)
	}
}

// The guard must find what a job leaves running, and end it when the owner is back.
func TestGuardEndsWhatTheJobLeaves(t *testing.T) {
	short, err := os.MkdirTemp("/private/tmp", "htc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	idle := filepath.Join(short, "idle")
	seconds := func(s string) {
		if err := os.WriteFile(idle, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seconds("1000")
	b := newBench(t, config{GuardSocket: filepath.Join(short, "s"), OwnerFile: filepath.Join(short, "owner"), IdleSeconds: 100, LeaveSeconds: 1, SimulateIdle: idle})
	program := filepath.Join(b.dir, "bin", "htc-mac")
	if err := checkWrapper(program); err != nil {
		// TestJobCannotLoadCodeIntoTheWrapper checks that the guard refuses to start.
		t.Skipf("the guard refuses to start on this Mac (%s): %v", sipStatus(t), err)
	}
	g := exec.Command(program, "guard")
	g.Stderr, g.Env = os.Stderr, bare()
	if err := g.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Process.Signal(syscall.SIGTERM); _ = g.Wait() }()
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("timed out waiting for", what)
			}
		}
	}
	report := func(text string) func() bool {
		return func() bool {
			data, _ := os.ReadFile(filepath.Join(short, "owner"))
			return strings.Contains(string(data), text)
		}
	}
	wait("the first report", report("MacReady = true"))
	seconds("1000 login")
	wait("somebody who is logged in", report("OwnerBack = true"))
	if out, err := b.run(nil, "/bin/echo", "started"); err == nil || strings.Contains(out, "started") {
		t.Error("a job started while somebody was logged in")
	}
	seconds("1000")
	wait("the end of the session", report("MacReady = true"))

	// The job leaves a daemon. It is slow about it, because without an account
	// for jobs the guard goes by descent, and misses what forks twice between two looks.
	name := "htc-left-" + filepath.Base(short)
	left := filepath.Join(b.job, name)
	src := filepath.Join(b.job, "left.c")
	code := "#include <unistd.h>\nint main(void) { if (fork()) { sleep(2); return 0; } setsid(); for (int i = 0; i < 3; i++) close(i); if (fork()) { sleep(1); return 0; } sleep(60); }"
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	command(t, "clang", "-o", left, src)
	if out, err := b.run(nil, left); err != nil {
		t.Fatal(err, out)
	}
	running := func() bool { return exec.Command("pgrep", "-f", name).Run() == nil }
	if !running() {
		t.Fatal("the job left nothing, so this test proves nothing")
	}
	seconds("0")
	wait("the owner's return", report("OwnerBack = true"))
	wait("the end of the job", func() bool { return !running() })
	if out, err := b.run(nil, "/bin/echo", "started"); err == nil || strings.Contains(out, "started") {
		t.Error("a job started while the owner was there")
	}

	// A wrapper put in place after the guard started is checked before each job.
	if err := ask(filepath.Join(short, "s"), "clean "+b.job); err != nil {
		t.Fatal("clean:", err)
	}
	data, err := os.ReadFile(program) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	plain := program + ".new"
	if err := os.WriteFile(plain, data, 0o755); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	command(t, "codesign", "-f", "-s", "-", plain)
	if err := os.Rename(plain, program); err != nil {
		t.Fatal(err)
	}
	if err := ask(filepath.Join(short, "s"), "clean "+b.job); err == nil || !refusal(err.Error()) {
		t.Error("the guard prepared a job for a wrapper without the hardened runtime:", err)
	}
}

// With a proxy set, its port is all of the network that a job can reach.
func TestOnlyTheProxyCanBeReached(t *testing.T) {
	// The test holds every port that it names, so that nothing else takes one.
	listen := func(share bool) (*net.TCPListener, string) {
		var lc net.ListenConfig
		if share {
			lc.Control = func(_, _ string, c syscall.RawConn) error {
				var err error
				if cerr := c.Control(func(fd uintptr) {
					err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEPORT, 1)
				}); cerr != nil {
					return cerr
				}
				return err
			}
		}
		l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		_, port, _ := net.SplitHostPort(l.Addr().String())
		return l.(*net.TCPListener), port
	}
	proxy, open := listen(false)
	_, shut := listen(false)
	// The job's own port. The job gets this listener as its input, and binds
	// the port beside it.
	own, port := listen(true)
	mine, _ := strconv.Atoi(port)
	b := newBench(t, config{Proxy: proxy.Addr().(*net.TCPAddr).Port, Port: mine})
	reach := func(host, port string) bool {
		_, err := b.run(nil, "/usr/bin/nc", "-z", "-w", "2", host, port)
		return err == nil
	}
	if !reach("127.0.0.1", open) {
		t.Error("the proxy cannot be reached")
	}
	if reach("127.0.0.1", shut) {
		t.Error("another port of this machine can be reached")
	}
	if reach("1.1.1.1", "443") {
		t.Error("the internet can be reached without the proxy")
	}

	src, self := filepath.Join(b.job, "self.c"), filepath.Join(b.job, "self")
	code := `#include <arpa/inet.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <unistd.h>
static int bound(int port) {
	struct sockaddr_in a = {.sin_len = sizeof a, .sin_family = AF_INET, .sin_port = htons(port)};
	inet_pton(AF_INET, "127.0.0.1", &a.sin_addr);
	int one = 1, s = socket(AF_INET, SOCK_STREAM, 0);
	setsockopt(s, SOL_SOCKET, SO_REUSEPORT, &one, sizeof one);
	int ok = bind(s, (struct sockaddr *)&a, sizeof a) == 0;
	close(s);
	return ok;
}
int main(void) {
	int port = atoi(getenv("HTC_PORT"));
	if (!bound(port)) { perror("bind its own port"); return 1; }
	if (bound(0)) { puts("bound another port"); return 1; }
	struct sockaddr_in a = {.sin_len = sizeof a, .sin_family = AF_INET, .sin_port = htons(port)};
	inet_pton(AF_INET, "127.0.0.1", &a.sin_addr);
	int c = socket(AF_INET, SOCK_STREAM, 0);
	if (connect(c, (struct sockaddr *)&a, sizeof a) != 0) { perror("connect to its own port"); return 1; }
	write(c, "hello", 5);
	fcntl(0, F_SETFL, fcntl(0, F_GETFL) & ~O_NONBLOCK);
	int in = accept(0, NULL, NULL);
	if (in < 0) { perror("accept on its own port"); return 1; }
	char got[6] = {0};
	read(in, got, 5);
	puts(got);
	return 0;
}`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	command(t, "clang", "-o", self, src)
	in, err := own.File()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := b.runWith(in, nil, "/bin/sh", "-c", `echo $https_proxy; exec "$0"`, self)
	if err != nil || !strings.Contains(out, "hello") || !strings.Contains(out, "http://localhost:"+open) {
		t.Error("the job cannot talk to itself on its own port:", err, out)
	}
}

// refusal reports whether msg is the guard's refusal of a wrapper that a
// job's DYLD_ variables reach, with System Integrity Protection on or off.
func refusal(msg string) bool {
	return strings.Contains(msg, "DYLD_") || strings.Contains(msg, "System Integrity Protection is off")
}
