// Package selftest runs before the machine joins the pool: it creates a job's
// container as the starter would, sees what works in it, and kills it the
// way evict does. It writes HTCondor configuration to standard output, or
// fails.
package selftest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

const (
	cgroup = "/host/cgroup/htc-jobs.slice"
	uid    = 1900000001
)

var wrapper = htcep.Lib + "/docker"

// An exit ends the test with a message.
type exit string

func (e exit) Error() string { return string(e) }

func waitFor(d time.Duration, check func() bool) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if check() {
			return true
		}
	}
	return false
}

func say(text string) { fmt.Fprintln(os.Stderr, "self-test:", text) }

// Main runs the test.
func Main([]string) int {
	err := run()
	if err == nil {
		return 0
	}
	if e, ok := errors.AsType[exit](err); ok {
		fmt.Fprintln(os.Stderr, string(e))
	} else {
		fmt.Fprintln(os.Stderr, "self-test: "+describe(err))
	}
	return 1
}

// methods say what each way to run .sif images means.
var methods = map[string]string{"fuse": ".sif images are mounted with FUSE", "unpacked": ".sif images are unpacked for each job",
	"no": ".sif images do not work here"}

func run() error {
	setting := htcep.Settings()
	sandbox := htcep.Execute + "/dir_0"
	name := fmt.Sprintf("HTCJob0_0__PID%d", os.Getpid())
	removeTree(sandbox)
	if err := os.Mkdir(sandbox, 0o700); err != nil {
		return err
	}
	if err := os.Chown(sandbox, uid, uid); err != nil {
		return err
	}
	var started *exec.Cmd
	exited := make(chan struct{})
	done := func() bool {
		select {
		case <-exited:
			return true
		default:
			return false
		}
	}
	defer func() {
		if started != nil && !done() {
			_ = started.Process.Signal(syscall.SIGKILL)
		}
		_ = exec.CommandContext(context.Background(), wrapper, "rm", "-f", name).Run() //nolint:gosec // a fixed command
		removeTree(sandbox)
	}()

	network, ok := htcep.Networks[setting["JOB_NETWORK"]]
	image, set := setting["IMAGE"]
	if !ok || !set {
		return errors.New("this machine is not configured")
	}
	create := exec.CommandContext(context.Background(), wrapper, "create", "--memory=512m", "--name", name, "--volume", sandbox+":"+sandbox, //nolint:gosec // fixed arguments
		"--workdir", sandbox, "--user", fmt.Sprintf("%d:%d", uid, uid), "--hostname", "self-test",
		"--network="+network.Name, "-e", "HOME="+sandbox, image, htcep.Lib+"/run-sif", "--self-test")
	create.Stderr = os.Stderr
	if err := create.Run(); err != nil {
		return commandError(create.Args, create.Path, err)
	}
	started = exec.CommandContext(context.Background(), wrapper, "start", "-a", name) //nolint:gosec // a fixed command
	started.Stdin, started.Stdout, started.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := started.Start(); err != nil {
		started = nil
		return commandError([]string{wrapper, "start", "-a", name}, wrapper, err)
	}
	go func() {
		_ = started.Wait()
		close(exited)
	}()
	if !waitFor(60*time.Second, func() bool { _, err := os.Stat(sandbox + "/result"); return err == nil || done() }) {
		return exit("self-test: a job's container did nothing for a minute")
	}
	text, _ := htcep.Read(sandbox + "/result")
	found := map[string]string{}
	for _, word := range htcep.Fields(text) {
		parts := strings.Split(word, "=")
		if len(parts) != 2 {
			return fmt.Errorf("the result has %s", htcep.Quote(word))
		}
		found[parts[0]] = parts[1]
	}
	if len(found) == 0 {
		return exit("self-test: a job's container did not run")
	}
	if err := kill(); err != nil {
		return exit(fmt.Sprintf("self-test: jobs are not under %s, so they could not be killed in an emergency: %s", cgroup, describe(err)))
	}
	if !waitFor(10*time.Second, done) {
		return exit("self-test: a job's container survived being killed")
	}
	method, ok := methods[found["SIF"]]
	if !ok {
		return fmt.Errorf("the result has SIF %s", htcep.Quote(found["SIF"]))
	}
	say(method)
	for _, a := range htcep.GPUArgs() {
		if strings.HasPrefix(a, "--gpus") {
			gpu, ok := found["GPU"]
			if !ok {
				return errors.New("the result has no GPU")
			}
			if gpu != "yes" {
				return exit("self-test: a job's container does not see the GPU")
			}
			break
		}
	}
	_, err := fmt.Printf("HasSIF = %s\nSifMethod = \"%s\"\n", pyBool(found["SIF"] != "no"), found["SIF"])
	return err
}

// kill kills every job's container, as evict would.
func kill() error {
	f, err := os.OpenFile(cgroup+"/cgroup.kill", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666) //nolint:gosec // a cgroup's file
	if err != nil {
		return err
	}
	_, err = f.WriteString("1")
	return errors.Join(err, f.Close())
}

func pyBool(b bool) string {
	if b {
		return "True"
	}
	return "False"
}

// removeTree removes a directory and what is in it. A link or a file stays.
func removeTree(path string) {
	if fi, err := os.Lstat(path); err == nil && fi.IsDir() {
		_ = os.RemoveAll(path)
	}
}

// failed is how a command failed, as a sentence.
type failed string

func (f failed) Error() string { return string(f) }

// commandError says how a command failed.
func commandError(args []string, path string, err error) error {
	if e, ok := errors.AsType[*exec.ExitError](err); ok {
		command := htcep.QuoteList(args)
		if ws, ok := e.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			if name := unix.SignalName(ws.Signal()); name != "" {
				return failed(fmt.Sprintf("Command '%s' died with <Signals.%s: %d>.", command, name, int(ws.Signal())))
			}
			return failed(fmt.Sprintf("Command '%s' died with unknown signal %d.", command, int(ws.Signal())))
		}
		return failed(fmt.Sprintf("Command '%s' returned non-zero exit status %d.", command, e.ExitCode()))
	}
	if e, ok := errors.AsType[*exec.Error](err); ok {
		if errno, ok := errors.AsType[syscall.Errno](e.Err); ok {
			return failed(fmt.Sprintf("[Errno %d] %s: %s", int(errno), strerror(errno), htcep.Quote(path)))
		}
		if errors.Is(e.Err, exec.ErrNotFound) {
			return failed(fmt.Sprintf("[Errno %d] %s: %s", int(syscall.ENOENT), strerror(syscall.ENOENT), htcep.Quote(path)))
		}
	}
	return err
}

// describe says what went wrong as the system does, with the file's name if
// one could not be opened or made.
func describe(err error) string {
	errno, ok := errors.AsType[syscall.Errno](err)
	if !ok {
		return err.Error()
	}
	if p, ok := errors.AsType[*fs.PathError](err); ok && p.Op != "write" && p.Op != "close" {
		return fmt.Sprintf("[Errno %d] %s: %s", int(errno), strerror(errno), htcep.Quote(p.Path))
	}
	if l, ok := errors.AsType[*os.LinkError](err); ok {
		return fmt.Sprintf("[Errno %d] %s: %s -> %s", int(errno), strerror(errno), htcep.Quote(l.Old), htcep.Quote(l.New))
	}
	return fmt.Sprintf("[Errno %d] %s", int(errno), strerror(errno))
}

// strerror is the system's description of an error number.
func strerror(errno syscall.Errno) string {
	text := errno.Error()
	r, n := utf8.DecodeRuneInString(text)
	return string(unicode.ToUpper(r)) + text[n:]
}
