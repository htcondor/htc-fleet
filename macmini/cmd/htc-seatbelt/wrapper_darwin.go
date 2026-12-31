package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

// forwarded are the signals that the starter sends a job.
var forwarded = []os.Signal{syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGINT, syscall.SIGHUP,
	syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGCONT, syscall.SIGTSTP}

// The re-executed program enters the sandbox and becomes the job. Its
// argv[0] is childName and its argv[1] childFlag, which the starter does not
// give: it runs the wrapper with USER_JOB_WRAPPER as argv[0].
const (
	childName = "htc-seatbelt (job)"
	childFlag = "--htc-seatbelt-enter-sandbox"
	// childReport is the file in which the child says why the job did not start.
	childReport = 3
)

// runWrapper is HTCondor's USER_JOB_WRAPPER. The starter runs it as the
// slot's account, with the job's command as its arguments. It starts itself
// again to run the job in the sandbox, stays outside as its parent, and
// exits as the job does. It returns the exit code if the job did not start.
func runWrapper(command []string) int {
	env := os.Environ()
	errFile, scratch := lookup(env, "_CONDOR_WRAPPER_ERROR_FILE"), lookup(env, "_CONDOR_SCRATCH_DIR")
	closeOnExec()
	_ = syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{})
	// Nothing of the job's may reach the configuration, which may use $ENV().
	os.Clearenv()
	_ = os.Setenv("PATH", safePath)

	var p *plan
	fail := func(err error) int {
		dir := scratch
		if p != nil {
			dir = p.dir
		}
		report(errFile, dir, err)
		return 1
	}
	program, err := self()
	if err != nil {
		return fail(err)
	}
	s, err := loadSettings(program)
	if err != nil {
		return fail(err)
	}
	a, err := whoAmI(s)
	if err != nil {
		return fail(err)
	}
	if p, err = prepare(s, a, env, command); err != nil {
		return fail(err)
	}
	if err := makeTmp(p.dir); err != nil {
		return fail(err)
	}

	signals := make(chan os.Signal, 16)
	signal.Notify(signals, forwarded...)
	r, w, err := os.Pipe()
	if err != nil {
		return fail(err)
	}
	cmd := &exec.Cmd{Path: program, Args: append([]string{childName, childFlag}, command...), Env: env,
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, ExtraFiles: []*os.File{w}}
	if err := cmd.Start(); err != nil {
		return fail(err)
	}
	_ = w.Close()
	go func() {
		for sig := range signals {
			_ = cmd.Process.Signal(sig)
		}
	}()
	// The pipe closes when the job starts. Until then the child can say why it did not.
	why, _ := io.ReadAll(io.LimitReader(r, 1<<16))
	_ = r.Close()
	err = cmd.Wait()
	sweep(p)
	signal.Stop(signals)
	if len(why) > 0 {
		return fail(errors.New(strings.TrimSpace(string(why))))
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return fail(err)
	}
	status := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if status.Signaled() {
		dieBy(status.Signal())
	}
	return status.ExitStatus()
}

// makeTmp makes the job's directory for temporary files.
func makeTmp(dir string) error {
	if err := os.Mkdir(filepath.Join(dir, ".tmp"), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

// report says why the job did not start: on the error output, and in the
// file that the starter names, which it puts in the job's log. The file
// must be directly in dir, the job's directory, which must be this account's.
func report(errFile, dir string, err error) {
	msg := "htc-seatbelt: " + strings.ReplaceAll(err.Error(), "\n", "; ")
	fmt.Fprintln(os.Stderr, msg)
	name, ok := errorPath(errFile, dir, os.Getuid())
	if !ok {
		return
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // checked by errorPath
	if err != nil {
		fmt.Fprintln(os.Stderr, "htc-seatbelt:", err)
		return
	}
	if _, err := fmt.Fprintln(f, msg); err != nil {
		fmt.Fprintln(os.Stderr, "htc-seatbelt:", err)
	}
	if err := f.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "htc-seatbelt:", err)
	}
}

// errorPath returns where to write the error, if errFile is a name directly
// in dir and dir is a directory of uid's.
func errorPath(errFile, dir string, uid int) (string, bool) {
	if errFile == "" || dir == "" || !filepath.IsAbs(errFile) || !filepath.IsAbs(dir) {
		return "", false
	}
	base := filepath.Base(errFile)
	if base == "." || base == ".." || base == "/" {
		return "", false
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(errFile))
	if err != nil {
		return "", false
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil || parent != dir {
		return "", false
	}
	var st syscall.Stat_t
	if syscall.Lstat(dir, &st) != nil || int(st.Uid) != uid || st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return "", false
	}
	return filepath.Join(dir, base), true
}
