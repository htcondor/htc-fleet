package main

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// confText is a file with every setting of c.
func confText(c *config) string {
	var b strings.Builder
	for _, kv := range c.conf() {
		fmt.Fprintf(&b, "%s = %s\n", kv[0], kv[1])
	}
	return b.String()
}

// bench is a pool's directories with a built wrapper, but without HTCondor.
type bench struct {
	dir, wrapper, job, probe string
}

func command(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

func newBench(t *testing.T, c config) *bench {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &bench{dir: dir, wrapper: filepath.Join(dir, "bin", "job-wrapper"), job: filepath.Join(dir, "execute", "dir_1")}
	for _, d := range []string{"bin", "etc/config.d", "execute/dir_1"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	program := filepath.Join(dir, "bin", "htc-mac")
	command(t, "go", "build", "-o", program, ".")
	// The hardened runtime is what keeps a job's DYLD_ variables out of the wrapper.
	command(t, "codesign", "-f", "-s", "-", "-o", "runtime", program)
	if err := os.Symlink("htc-mac", b.wrapper); err != nil {
		t.Fatal(err)
	}
	c.Execute = filepath.Join(dir, "execute")
	if c.IdleSeconds == 0 {
		c.IdleSeconds = 900
	}
	if err := os.WriteFile(filepath.Join(dir, "etc", packageConf), []byte(confText(&c)), 0o600); err != nil {
		t.Fatal(err)
	}
	b.probe = filepath.Join(b.job, "probe")
	command(t, "clang", "-Wno-deprecated-declarations", "-o", b.probe, "../../probe/probe.c", "-framework", "IOKit", "-framework", "CoreFoundation")
	return b
}

// bare is an environment with nothing of the person who runs the tests.
func bare() []string { return []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"} }

// run runs a command as a job would be and returns its output.
func (b *bench) run(env []string, args ...string) (string, error) {
	return b.runWith(nil, env, args...)
}

// runWith is run with stdin as the job's input.
func (b *bench) runWith(stdin *os.File, env []string, args ...string) (string, error) {
	cmd := exec.Command(b.wrapper, args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	cmd.Dir = b.job
	cmd.Env = append(append(bare(), "_CONDOR_SCRATCH_DIR="+b.job), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// machNames lists every Mach service that launchd offers in this session.
func machNames(t *testing.T, file string) int {
	t.Helper()
	names := map[string]bool{}
	re := regexp.MustCompile(`(?m)^\s.*\s"?([A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+){2,})"?(?: => .*)?$`)
	for _, domain := range []string{"system", "gui/" + strconv.Itoa(os.Getuid()), "user/" + strconv.Itoa(os.Getuid())} {
		out, _ := exec.Command("launchctl", "print", domain).Output()
		for _, m := range re.FindAllStringSubmatch(string(out), -1) {
			names[m[1]] = true
		}
	}
	var list []string
	for name := range names {
		list = append(list, name)
	}
	slices.Sort(list)
	if err := os.WriteFile(file, []byte(strings.Join(list, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return len(list)
}

func TestHostileJob(t *testing.T) {
	t.Run("with the GPU", func(t *testing.T) { hostileJob(t, true) })
	t.Run("without the GPU", func(t *testing.T) { hostileJob(t, false) })
}

func hostileJob(t *testing.T, gpu bool) {
	b := newBench(t, config{GPU: gpu, MemoryMB: 1000})

	// What belongs to others
	victim := filepath.Join(b.dir, "victim")
	if err := os.Mkdir(victim, 0o777); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(victim, "secret")
	if err := os.WriteFile(secret, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A Unix socket's name must be short, so it cannot be below t.TempDir.
	short, err := os.MkdirTemp("/tmp", "htc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	unix, err := net.Listen("unix", filepath.Join(short, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close()
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	shm := fmt.Sprintf("/htc-victim.%d", os.Getpid())
	other := exec.Command(b.probe, "victim", shm)
	in, _ := other.StdinPipe()
	out, _ := other.StdoutPipe()
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); _ = other.Wait() }()
	if line, _ := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
		t.Fatal("the victim did not start")
	}
	home := filepath.Join(b.dir, "home")
	if err := os.MkdirAll(filepath.Join(home, "Library", "Keychains"), 0o755); err != nil {
		t.Fatal(err)
	}
	// HTCondor's files, which the job's account could read but for the sandbox
	condor := map[string]string{
		"PROBE_CONFIG": filepath.Join(b.dir, "etc", packageConf),
		"PROBE_TOKEN":  filepath.Join(b.dir, "tokens.d", "pool"),
		"PROBE_LOG":    filepath.Join(b.dir, "log", "StartLog"),
		"PROBE_SPOOL":  filepath.Join(b.dir, "spool", "job_queue.log"),
		"PROBE_SLOT":   filepath.Join(b.dir, "execute", "dir_2", "_condor_stdout"),
	}
	var condorEnv []string
	for name, file := range condor {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(file); err != nil {
			if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		condorEnv = append(condorEnv, name+"="+file)
	}
	condorChecks := []string{"HTCondor's configuration", "HTCondor's token", "HTCondor's log", "HTCondor's spool", "another slot's job"}
	theirs := []string{secret, filepath.Join(short, "s"), strconv.Itoa(tcp.Addr().(*net.TCPAddr).Port), strconv.Itoa(other.Process.Pid), shm}

	// Outside the sandbox each of these works, or the probe proves nothing.
	control := exec.Command(b.probe, theirs...)
	control.Dir = b.job
	control.Env = append(append(bare(), "PROBE_CONTROL=1", "PROBE_HOME="+home), condorEnv...)
	text, _ := control.CombinedOutput()
	if n := strings.Count(string(text), "open "); n < 32 || strings.Contains(string(text), "blocked ") {
		t.Fatalf("outside the sandbox:\n%s", text)
	}
	for _, what := range condorChecks {
		if !strings.Contains(string(text), "open file: read "+what+"\n") {
			t.Fatalf("outside the sandbox the probe cannot read %s:\n%s", what, text)
		}
	}
	for line := range strings.Lines(string(text)) {
		if what, ok := strings.CutPrefix(line, "absent "); ok {
			t.Logf("not on this Mac, so not tried: %s", strings.TrimSpace(what))
		}
	}

	names := filepath.Join(b.job, "names")
	if n := machNames(t, names); n < 100 {
		t.Fatalf("only %d Mach services found", n)
	}
	report, _ := b.run(append([]string{"PROBE_HOME=" + home}, condorEnv...), append(append([]string{b.probe}, theirs...), names)...)
	t.Log(report)
	for _, m := range regexp.MustCompile(`left segment (\d+)`).FindAllStringSubmatch(report, -1) {
		command(t, "ipcrm", "-m", m[1])
	}
	if !strings.Contains(report, "Mach services tried") {
		t.Fatal("the probe did not finish")
	}
	for _, what := range condorChecks {
		if !strings.Contains(report, "blocked file: read "+what+"\n") {
			t.Errorf("the probe did not find reading %s blocked", what)
		}
	}
	var allowed []string
	if gpu {
		allowed = append(allowed, "mach: com.apple.MTLCompilerService")
	}
	for line := range strings.Lines(report) {
		if what, ok := strings.CutPrefix(strings.TrimSpace(line), "open "); ok && !slices.Contains(allowed, what) {
			t.Errorf("a job can: %s", what)
		}
	}
}
