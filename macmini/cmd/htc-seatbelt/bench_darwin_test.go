package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// built is htc-seatbelt as the tests run it: for tests, so that it signals
// nothing after a job, and with the hardened runtime.
var built string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "htc-seatbelt")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	built = filepath.Join(dir, "htc-seatbelt")
	for _, args := range [][]string{
		{"go", "build", "-tags", "htc_seatbelt_bench", "-o", built, "."},
		{"codesign", "-f", "-s", "-", "-o", "runtime", built},
	} {
		if out, err := exec.CommandContext(context.Background(), args[0], args[1:]...).CombinedOutput(); err != nil { //nolint:gosec // the test's own build
			fmt.Fprintf(os.Stderr, "%v: %v\n%s", args, err, out)
			os.Exit(1)
		}
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func command(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput() //nolint:gosec // the test's own commands
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

// bench is an installed htc-seatbelt and an execute directory with one job's
// directory, but no HTCondor.
type bench struct {
	dir, program, job, errFile string
}

// newBench installs htc-seatbelt with the configuration that runs jobs as
// the person who runs the tests, and extra after it.
func newBench(t *testing.T, extra string) *bench {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &bench{dir: dir, program: filepath.Join(dir, "bin", "htc-seatbelt"), job: filepath.Join(dir, "execute", "dir_1", "scratch")}
	b.errFile = filepath.Join(b.job, ".job_wrapper_failure")
	for _, d := range []string{"bin", "etc", "execute/dir_1/scratch"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil { //nolint:gosec // as installed
			t.Fatal(err)
		}
	}
	command(t, "cp", built, b.program)
	if err := os.Symlink("htc-seatbelt", filepath.Join(dir, "bin", adminName)); err != nil {
		t.Fatal(err)
	}
	b.configure(t, extra)
	return b
}

func (b *bench) configure(t *testing.T, extra string) {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	conf := fmt.Sprintf(`EXECUTE = %s
DEDICATED_EXECUTE_ACCOUNT_REGEXP = %s
SLOT1_USER = %s
USER_JOB_WRAPPER = %s
ENABLE_SSH_TO_JOB = False
STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS = True
SEATBELT_MAX_PROCESSES = 0
%s
`, filepath.Join(b.dir, "execute"), regexp.QuoteMeta(me.Username), me.Username, b.program, extra)
	writeFile(t, filepath.Join(b.dir, "etc", "condor_config"), conf, 0o644)
}

// bare is an environment with nothing of the person who runs the tests.
func bare() []string { return []string{"PATH=" + safePath} }

// cmd is the wrapper as the starter runs it, with the job's command.
func (b *bench) cmd(t *testing.T, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(t.Context(), b.program, args...) //nolint:gosec // the test's own build
	cmd.Dir = b.job
	cmd.Env = append(append(bare(), "_CONDOR_SCRATCH_DIR="+b.job, "_CONDOR_WRAPPER_ERROR_FILE="+b.errFile), env...)
	return cmd
}

// run runs a job and returns its output.
func (b *bench) run(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	out, err := b.cmd(t, env, args...).CombinedOutput()
	return string(out), err
}

// compile builds C source into the job's directory.
func (b *bench) compile(t *testing.T, name, code string, flags ...string) string {
	t.Helper()
	src, program := filepath.Join(b.dir, name+".c"), filepath.Join(b.job, name)
	if strings.HasSuffix(name, ".m") {
		src, program = filepath.Join(b.dir, name), filepath.Join(b.job, strings.TrimSuffix(name, ".m"))
	}
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	command(t, "clang", append([]string{"-o", program, src}, flags...)...)
	return program
}

func (b *bench) sweepLog() string {
	data, _ := os.ReadFile(filepath.Join(b.dir, "sweep.log")) //nolint:gosec // the test's own
	return string(data)
}

func exitStatus(err error) (syscall.WaitStatus, bool) {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return 0, false
	}
	return exit.Sys().(syscall.WaitStatus), true
}

func TestJobRunsAndItsExitCodePropagates(t *testing.T) {
	b := newBench(t, "")
	out, err := b.run(t, nil, "/bin/sh", "-c", "echo hello from $HOME; exit 7")
	if ws, ok := exitStatus(err); !ok || ws.ExitStatus() != 7 {
		t.Errorf("exit: %v", err)
	}
	if out != "hello from "+b.job+"\n" {
		t.Errorf("output: %q", out)
	}
	if out, err := b.run(t, nil, "/usr/bin/true"); err != nil {
		t.Errorf("%v: %s", err, out)
	}
	if _, err := os.Stat(b.errFile); err == nil {
		t.Error("a job that ran left an error")
	}
	// After the job the wrapper leaves alone the processes of an account
	// that somebody is logged in as, as the person who runs the tests is.
	if log := b.sweepLog(); !strings.Contains(log, "note not cleaning up after the job: uid "+strconv.Itoa(os.Getuid())) || strings.Contains(log, "kill") {
		t.Errorf("sweep.log:\n%s", log)
	}
}

// A job whose command is named as an admin command runs.
func TestJobNamedLikeAnAdminCommandRuns(t *testing.T) {
	b := newBench(t, "")
	job := b.compile(t, "job", `#include <stdio.h>
int main(int c, char **v) { printf("job %s ran\n", v[0]); return 0; }`)
	for _, name := range []string{"profile", "check", adminName, childFlag} {
		command(t, "cp", job, filepath.Join(b.job, name))
		out, err := b.run(t, nil, name)
		if err != nil || out != "job "+name+" ran\n" {
			t.Errorf("%s: %v: %q", name, err, out)
		}
	}
	if out, err := b.run(t, nil); err == nil || !strings.Contains(out, "no command") {
		t.Errorf("without a command: %v %s", err, out)
	}
}

func TestSignalsReachTheJob(t *testing.T) {
	b := newBench(t, "")
	start := func(script string) (*exec.Cmd, *bufio.Reader) {
		t.Helper()
		cmd := b.cmd(t, nil, "/bin/sh", "-c", script)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReader(out)
		if line, err := r.ReadString('\n'); line != "ready\n" {
			t.Fatalf("the job did not start: %q %v", line, err)
		}
		return cmd, r
	}

	// A job that catches SIGTERM exits as it likes.
	cmd, r := start(`trap 'echo term; exit 7' TERM; echo ready; while :; do sleep 0.05; done`)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	line, _ := r.ReadString('\n')
	err := cmd.Wait()
	if ws, ok := exitStatus(err); line != "term\n" || !ok || ws.ExitStatus() != 7 {
		t.Errorf("the job did not see SIGTERM: %q %v", line, err)
	}

	// A job that does not dies by it, and so does the wrapper.
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		cmd, _ = start(`echo ready; exec /bin/sleep 30`)
		begun := time.Now()
		if err := cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
		err = cmd.Wait()
		if ws, ok := exitStatus(err); !ok || !ws.Signaled() || ws.Signal() != sig || time.Since(begun) > 10*time.Second {
			t.Errorf("%v: the wrapper ended with %v", sig, err)
		}
	}

	// A job that is stopped and continued goes on.
	cmd, r = start(`trap 'echo cont' CONT; echo ready; while :; do sleep 0.05; done`)
	for _, sig := range []syscall.Signal{syscall.SIGTSTP, syscall.SIGCONT} {
		if err := cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
	}
	if line, _ := r.ReadString('\n'); line != "cont\n" {
		t.Errorf("after SIGTSTP and SIGCONT: %q", line)
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
}

// What goes wrong before the job starts lands in the starter's error file.
func TestErrorsLandInTheErrorFile(t *testing.T) {
	b := newBench(t, "")
	marker := filepath.Join(b.job, "ran")
	errorText := func() string {
		t.Helper()
		data, err := os.ReadFile(b.errFile) //nolint:gosec // the test's own
		if err != nil {
			t.Fatal("no error file:", err)
		}
		if err := os.Remove(b.errFile); err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	// After the wrapper started itself again and entered the sandbox, the job cannot start.
	out, err := b.run(t, nil, "/nonexistent/job")
	if ws, ok := exitStatus(err); !ok || ws.ExitStatus() != 1 {
		t.Errorf("exit: %v %s", err, out)
	}
	if text := errorText(); !strings.HasPrefix(text, "htc-seatbelt: /nonexistent/job: no such file or directory") {
		t.Errorf("error file: %q", text)
	}
	// A job that the sandbox keeps from running
	if _, err := b.run(t, nil, filepath.Join(b.dir, "bin", "htc-seatbelt")); err == nil {
		t.Error("a program outside the job's directory ran")
	} else if text := errorText(); !strings.Contains(text, "operation not permitted") {
		t.Errorf("error file: %q", text)
	}

	// Before: a setting that the wrapper refuses, or an account that is not a slot's.
	for extra, want := range map[string]string{
		"ENABLE_SSH_TO_JOB = True":                        "ENABLE_SSH_TO_JOB = True: must be False",
		"STARTER_ALLOW_JOB_PRE_AND_POST_CMD = True":       "STARTER_ALLOW_JOB_PRE_AND_POST_CMD",
		"SEATBELT_NETWORK = everything":                   "SEATBELT_NETWORK",
		"DEDICATED_EXECUTE_ACCOUNT_REGEXP = htcslot[0-9]": "does not match DEDICATED_EXECUTE_ACCOUNT_REGEXP",
	} {
		b.configure(t, extra)
		out, err := b.run(t, nil, "/usr/bin/touch", marker)
		if err == nil {
			t.Errorf("%s: the job ran: %s", extra, out)
		}
		if text := errorText(); !strings.Contains(text, want) || strings.Count(text, "\n") != 1 {
			t.Errorf("%s: error file %q", extra, text)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%s: the job ran", extra)
		}
	}
	b.configure(t, "")

	// What the job sets in its environment counts for nothing.
	for _, env := range [][]string{
		{"CONDOR_CONFIG=/dev/null"},
		{"_CONDOR_ENABLE_SSH_TO_JOB=True"},
		{"_CONDOR_SCRATCH_DIR=/private/tmp"}, // the starter sets its own after the job's
	} {
		cmd := b.cmd(t, nil, "/bin/sh", "-c", "echo $HOME")
		cmd.Env = append(append(bare(), env...), "_CONDOR_SCRATCH_DIR="+b.job, "_CONDOR_WRAPPER_ERROR_FILE="+b.errFile)
		if out, err := cmd.CombinedOutput(); err != nil || string(out) != b.job+"\n" {
			t.Errorf("%v: %v %s", env, err, out)
		}
	}
	if _, err := b.run(t, []string{"_CONDOR_SEATBELT_NETWORK=everything"}, "/usr/bin/true"); err != nil {
		t.Error("a job's _CONDOR_ variable was read as a setting:", err)
	}

	// The error goes nowhere but the job's directory.
	elsewhere := filepath.Join(b.dir, "elsewhere")
	if _, err := b.run(t, []string{"_CONDOR_WRAPPER_ERROR_FILE=" + elsewhere}, "/nonexistent/job"); err == nil {
		t.Error("the job ran")
	}
	if _, err := os.Stat(elsewhere); err == nil {
		t.Error("the error went outside the job's directory")
	}
}

// listen holds a TCP port of this machine for the test, so that nothing else takes it.
func listen(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

func TestTheSandboxIsInForce(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	port := listen(t)
	b := newBench(t, "")
	secret := filepath.Join(b.dir, "secret")
	writeFile(t, secret, "x", 0o644)
	config := filepath.Join(b.dir, "etc", "condor_config")
	slot := filepath.Join(b.dir, "execute", "dir_2")
	if err := os.Mkdir(slot, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(slot, "_condor_stdout"), "x", 0o600)
	for _, args := range [][]string{{"/bin/ls", home}, {"/bin/cat", config}, {"/bin/ls", slot}} {
		if out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil || len(out) == 0 { //nolint:gosec // the test's own
			t.Fatalf("outside the sandbox: %v: %v %s", args, err, out)
		}
	}
	for what, args := range map[string][]string{
		"list the home directory of the person who runs the tests": {"/bin/ls", home},
		"read a file outside its directory":                        {"/bin/cat", secret},
		"read HTCondor's configuration":                            {"/bin/cat", config},
		"list another slot's directory":                            {"/bin/ls", slot},
		"write outside its directory":                              {"/usr/bin/touch", filepath.Join(b.dir, "made")},
		"reach the network":                                        {"/usr/bin/nc", "-z", "-w", "2", "127.0.0.1", port},
		"see others' processes":                                    {"/bin/ps", "-p", strconv.Itoa(os.Getpid())},
	} {
		if out, err := b.run(t, nil, args...); err == nil {
			t.Errorf("a job can %s: %s", what, out)
		}
	}
	if out, err := b.run(t, nil, "/bin/sh", "-c", "echo x > file && cat file && echo y > $TMPDIR/t && cat $TMPDIR/t"); err != nil || out != "x\ny\n" {
		t.Errorf("the job cannot use its own directory: %v %s", err, out)
	}

	// With SEATBELT_NETWORK = full it can, and it can look up names.
	lookup := b.compile(t, "lookup", `#include <netdb.h>
#include <stdio.h>
int main(int c, char **v) { struct addrinfo *a; int e = getaddrinfo(v[1], "80", NULL, &a); if (e) { puts(gai_strerror(e)); return 1; } puts("found"); return 0; }`)
	if out, err := b.run(t, nil, lookup, "localhost"); err == nil {
		t.Errorf("a job without the network looked up a name: %s", out)
	}
	b.configure(t, "SEATBELT_NETWORK = full")
	if out, err := b.run(t, nil, "/usr/bin/nc", "-z", "-w", "2", "127.0.0.1", port); err != nil {
		t.Errorf("with the network, a job cannot reach it: %v %s", err, out)
	}
	if out, err := b.run(t, nil, lookup, "localhost"); err != nil || out != "found\n" {
		t.Errorf("with the network, a job cannot look up names: %v %s", err, out)
	}
	if out, err := b.run(t, nil, "/bin/cat", secret); err == nil {
		t.Errorf("with the network, a job can read a file outside its directory: %s", out)
	}
}

func TestSemaphores(t *testing.T) {
	b := newBench(t, "")
	sem := b.compile(t, "sem", `#include <errno.h>
#include <fcntl.h>
#include <semaphore.h>
#include <stdio.h>
#include <string.h>
int main(int c, char **v) {
	sem_t *s = sem_open(v[1], O_CREAT | O_EXCL, 0600, 1);
	if (s == SEM_FAILED) { printf("denied: %s\n", strerror(errno)); return 1; }
	sem_close(s);
	sem_unlink(v[1]);
	puts("made");
	return 0;
}`)
	name := fmt.Sprintf("/mp-htcsb%d", os.Getpid())
	if out, err := b.run(t, nil, sem, name); err == nil || !strings.Contains(out, "denied") {
		t.Errorf("without SEATBELT_POSIX_SEMAPHORES: %v %s", err, out)
	}
	b.configure(t, "SEATBELT_POSIX_SEMAPHORES = True")
	if out, err := b.run(t, nil, sem, name); err != nil || out != "made\n" {
		t.Errorf("with SEATBELT_POSIX_SEMAPHORES: %v %s", err, out)
	}
	if out, err := b.run(t, nil, sem, "/htcsb"+strconv.Itoa(os.Getpid())); err == nil {
		t.Errorf("a semaphore not named /mp-: %s", out)
	}
}

// What the starter, or the person who runs the tests, has open does not reach the job.
func TestFilesDoNotLeakToTheJob(t *testing.T) {
	b := newBench(t, "")
	fds := b.compile(t, "fds", `#include <fcntl.h>
#include <stdio.h>
int main(void) { int n = 0; for (int fd = 3; fd < 65536; fd++) if (fcntl(fd, F_GETFD) != -1) { printf("open %d\n", fd); n++; } printf("%d open\n", n); return 0; }`)
	f, err := os.Open(b.program) //nolint:gosec // the test's own build
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	// Without close-on-exec, as a file that the starter inherited would be:
	// a low one, one above 4096 if the limit allows it, and the highest allowed.
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		t.Fatal(err)
	}
	highest := int(min(rl.Cur, 65536)) - 1 //nolint:gosec // bounded above
	want := []int{9, highest}
	if highest > 5000 {
		want = append(want, 5000)
	}
	for _, fd := range want {
		if err := syscall.Dup2(int(f.Fd()), fd); err != nil {
			t.Fatal(fd, err)
		}
		defer func() { _ = syscall.Close(fd) }()
	}
	cmd := exec.CommandContext(t.Context(), fds) //nolint:gosec // the test's own
	if out, _ := cmd.CombinedOutput(); !strings.Contains(string(out), "open "+strconv.Itoa(highest)+"\n") {
		t.Fatalf("the files do not reach a program without the wrapper, so this test proves nothing: %s", out)
	}
	if out, err := b.run(t, nil, fds); err != nil || out != "0 open\n" {
		t.Errorf("%v: %s", err, out)
	}
}

func TestLimits(t *testing.T) {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(rlimitNPROC, &rl); err != nil {
		t.Fatal(err)
	}
	n := rl.Cur - 1
	b := newBench(t, fmt.Sprintf("SEATBELT_MAX_PROCESSES = %d\nSEATBELT_MAX_OPEN_FILES = 1000", n))
	out, err := b.run(t, nil, "/bin/sh", "-c", "ulimit -u; ulimit -Hu; ulimit -n; ulimit -Hn; ulimit -c")
	if want := fmt.Sprintf("%d\n%d\n1000\n1000\n0\n", n, n); err != nil || out != want {
		t.Errorf("%v: %q, want %q", err, out, want)
	}
	b.configure(t, "SEATBELT_MAX_OPEN_FILES = 0\nSEATBELT_MEMORY_MB = 50")
	hog := b.compile(t, "hog", `#include <stdlib.h>
#include <string.h>
int main(int c, char **v) { for (int i = atoi(v[1]); i > 0; i -= 10) memset(malloc(10 << 20), 1, 10 << 20); return 0; }`)
	if out, err := b.run(t, nil, hog, "20"); err != nil {
		t.Error("a job within its memory failed:", err, out)
	}
	if ws, ok := exitStatus(func() error { _, err := b.run(t, nil, hog, "200"); return err }()); !ok || ws.Signal() != syscall.SIGKILL {
		t.Error("a job over its memory was not killed:", ws)
	}
}

// A job's DYLD_ variables cannot load code into the wrapper, which runs
// outside the sandbox, nor into the program that it starts again.
func TestJobCannotLoadCodeIntoTheWrapper(t *testing.T) {
	b := newBench(t, "")
	trace := filepath.Join(b.dir, "trace")
	lib := filepath.Join(b.job, "evil.dylib")
	src := filepath.Join(b.dir, "evil.c")
	writeFile(t, src, `#include <fcntl.h>
#include <stdlib.h>
__attribute__((constructor)) static void f(void) { open(getenv("TRACE"), O_CREAT | O_WRONLY, 0600); }`, 0o600)
	command(t, "clang", "-dynamiclib", "-o", lib, src)
	env := []string{"DYLD_INSERT_LIBRARIES=" + lib, "TRACE=" + trace}
	admin := filepath.Join(b.dir, "bin", adminName)
	out, err := exec.CommandContext(t.Context(), admin, "check").CombinedOutput() //nolint:gosec // the test's own build
	if !strings.Contains(sipStatus(t), "enabled") {
		t.Skipf("System Integrity Protection is off: %s", out)
	}
	// The test's build is the only problem that check finds.
	if err == nil || strings.TrimSpace(string(out)) != "problem: this htc-seatbelt is built for tests" {
		t.Errorf("check: %v\n%s", err, out)
	}
	if out, err := b.run(t, env, "/bin/sh", "-c", "echo ran"); err != nil || out != "ran\n" {
		t.Errorf("%v %s", err, out)
	}
	if _, err := os.Stat(trace); err == nil {
		t.Error("the job's library ran outside the sandbox")
	}
	// Without the hardened runtime it does, so the checks above mean something.
	command(t, "codesign", "-f", "-s", "-", b.program)
	out, _ = exec.CommandContext(t.Context(), admin, "check").CombinedOutput() //nolint:gosec // the test's own build
	if !strings.Contains(string(out), "a job's DYLD_ variables reach") {
		t.Errorf("check passes a wrapper without the hardened runtime:\n%s", out)
	}
	_, _ = b.run(t, env, "/usr/bin/true")
	if _, err := os.Stat(trace); err != nil {
		t.Error("the library never ran, so this test proves nothing")
	}
}

func sipStatus(t *testing.T) string {
	out, _ := exec.CommandContext(t.Context(), "/usr/bin/csrutil", "status").CombinedOutput()
	return string(out)
}

func TestAdminCommands(t *testing.T) {
	b := newBench(t, "SEATBELT_GPU = True\nSEATBELT_SOFTWARE = /usr/local/bin")
	admin := filepath.Join(b.dir, "bin", adminName)
	out := command(t, admin, "profile")
	if !strings.Contains(out, "(deny default)") || !strings.Contains(out, "AGXDeviceUserClient") || strings.Contains(out, ";@") {
		t.Errorf("profile:\n%s", out)
	}
	for _, args := range [][]string{nil, {"wrapper"}, {"profile", "x"}} {
		if out, err := exec.CommandContext(t.Context(), admin, args...).CombinedOutput(); err == nil || !strings.Contains(string(out), "usage") { //nolint:gosec // the test's own build
			t.Errorf("%v: %v %s", args, err, out)
		}
	}
	b.configure(t, "ENABLE_SSH_TO_JOB = True\nSEATBELT_SOFTWARE = /nonexistent/sw\nUSER_JOB_WRAPPER = /bin/sh\nSLOT2_USER = nobody")
	out2, err := exec.CommandContext(t.Context(), admin, "check").CombinedOutput() //nolint:gosec // the test's own build
	if err == nil {
		t.Error("check passed")
	}
	for _, want := range []string{"ENABLE_SSH_TO_JOB = True: must be False"} {
		if !strings.Contains(string(out2), want) {
			t.Errorf("check does not say %q:\n%s", want, out2)
		}
	}
	b.configure(t, "SEATBELT_SOFTWARE = /nonexistent/sw\nUSER_JOB_WRAPPER = /bin/sh\nSLOT2_USER = nobody")
	out2, _ = exec.CommandContext(t.Context(), admin, "check").CombinedOutput() //nolint:gosec // the test's own build
	for _, want := range []string{"SEATBELT_SOFTWARE: /nonexistent/sw is not a directory", `USER_JOB_WRAPPER = "/bin/sh"`, "SLOT2_USER = nobody"} {
		if !strings.Contains(string(out2), want) {
			t.Errorf("check does not say %q:\n%s", want, out2)
		}
	}
}

// metal makes a device, compiles a kernel at run time and checks what it computes.
const metal = `#import <Metal/Metal.h>
#include <stdio.h>
int main(void) { @autoreleasepool {
	id<MTLDevice> d = MTLCreateSystemDefaultDevice();
	if (!d) { puts("no device"); return 1; }
	NSError *e = nil;
	id<MTLLibrary> lib = [d newLibraryWithSource:@"kernel void k(device float *a [[buffer(0)]], uint i [[thread_position_in_grid]]) { a[i] = a[i] * 2.0 + 1.0; }" options:nil error:&e];
	if (!lib) { puts("no compiler"); return 2; }
	id<MTLComputePipelineState> ps = [d newComputePipelineStateWithFunction:[lib newFunctionWithName:@"k"] error:&e];
	if (!ps) { puts("no pipeline"); return 3; }
	int n = 1 << 20;
	id<MTLBuffer> b = [d newBufferWithLength:n * sizeof(float) options:MTLResourceStorageModeShared];
	float *a = b.contents;
	for (int i = 0; i < n; i++) a[i] = i;
	id<MTLCommandBuffer> cb = [[d newCommandQueue] commandBuffer];
	id<MTLComputeCommandEncoder> en = [cb computeCommandEncoder];
	[en setComputePipelineState:ps];
	[en setBuffer:b offset:0 atIndex:0];
	[en dispatchThreads:MTLSizeMake(n, 1, 1) threadsPerThreadgroup:MTLSizeMake(256, 1, 1)];
	[en endEncoding];
	[cb commit];
	[cb waitUntilCompleted];
	for (int i = 0; i < n; i += 4099) if (a[i] != i * 2.0f + 1.0f) { puts("wrong result"); return 4; }
	puts("computed");
	return 0;
}}`

// A job with SEATBELT_GPU computes on the GPU with Metal; a job without it has no GPU.
func TestGPU(t *testing.T) {
	if out, _ := exec.CommandContext(t.Context(), "ioreg", "-r", "-c", "AGXAccelerator", "-d", "1").Output(); !strings.Contains(string(out), "AGXAccelerator") {
		t.Skip("this Mac has no Apple GPU")
	}
	b := newBench(t, "")
	program := b.compile(t, "metal.m", metal, "-fobjc-arc", "-framework", "Metal", "-framework", "Foundation")
	if out, err := b.run(t, nil, program); err == nil || !strings.Contains(out, "no device") {
		t.Error("a job without the GPU has one:", err, out)
	}
	b.configure(t, "SEATBELT_GPU = True")
	if out, err := b.run(t, nil, program); err != nil || !strings.Contains(out, "computed") {
		t.Error("a job with the GPU cannot use it:", err, out)
	}
}
