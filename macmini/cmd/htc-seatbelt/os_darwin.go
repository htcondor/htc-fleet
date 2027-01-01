package main

/*
#include <pthread.h>
#include <signal.h>
#include <string.h>
#include <utmpx.h>

// die_by ends this process by sig, as if sig had not been caught.
static void die_by(int sig) {
	struct sigaction sa;
	memset(&sa, 0, sizeof sa);
	sa.sa_handler = SIG_DFL;
	sigemptyset(&sa.sa_mask);
	sigaction(sig, &sa, NULL);
	sigset_t set;
	sigemptyset(&set);
	sigaddset(&set, sig);
	pthread_sigmask(SIG_UNBLOCK, &set, NULL);
	raise(sig);
}

// next_login copies the name of the next logged-in user to name, and returns
// 0 once there are no more.
static int next_login(char *name, size_t size) {
	struct utmpx *u;
	while ((u = getutxent()) != NULL) {
		if (u->ut_type != USER_PROCESS) continue;
		size_t n = strnlen(u->ut_user, sizeof u->ut_user);
		if (n >= size) n = size - 1;
		memcpy(name, u->ut_user, n);
		name[n] = 0;
		return 1;
	}
	return 0;
}
*/
import "C"

import (
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// dieBy ends this process by sig, so that its parent sees what the job's
// parent would have seen.
func dieBy(sig syscall.Signal) {
	signal.Reset(sig)
	C.die_by(C.int(sig))
	time.Sleep(time.Second)
	os.Exit(128 + int(sig))
}

// loggedIn returns the uids of the users who are logged in, and of the
// owner of the console.
func loggedIn() []int {
	var uids []int
	var st syscall.Stat_t
	if syscall.Stat("/dev/console", &st) == nil {
		uids = append(uids, int(st.Uid))
	}
	var buf [256]C.char
	C.setutxent()
	defer C.endutxent()
	for C.next_login(&buf[0], C.size_t(len(buf))) != 0 {
		name := C.GoString((*C.char)(unsafe.Pointer(&buf[0])))
		if u, err := user.Lookup(name); err == nil {
			if n, err := strconv.Atoi(u.Uid); err == nil {
				uids = append(uids, n)
			}
		}
	}
	return uids
}

// closeOnExec keeps every file that this process has open, but its input and
// output, from reaching the programs it runs.
func closeOnExec() {
	if names, err := readDir("/dev/fd"); err == nil {
		for _, name := range names {
			if fd, err := strconv.Atoi(name); err == nil && fd > 2 {
				syscall.CloseOnExec(fd)
			}
		}
		return
	}
	// Without /dev/fd, every number that a file can have.
	limit := 1 << 16
	var rl syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl) == nil && rl.Cur < 1<<31 {
		limit = max(limit, int(rl.Cur))
	}
	if n, err := unix.SysctlUint32("kern.maxfilesperproc"); err == nil {
		limit = max(limit, int(n))
	}
	for fd := 3; fd < limit; fd++ {
		syscall.CloseOnExec(fd)
	}
}

// readDir lists the names in dir.
func readDir(dir string) ([]string, error) {
	f, err := os.Open(dir) //nolint:gosec // a fixed name
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.Readdirnames(-1)
}

// self is this program, without symbolic links.
func self() (string, error) {
	program, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(program)
}

// isPipe says whether fd is an open pipe.
func isPipe(fd int) bool {
	var st syscall.Stat_t
	return syscall.Fstat(fd, &st) == nil && st.Mode&syscall.S_IFMT == syscall.S_IFIFO
}
