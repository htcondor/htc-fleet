package sandbox

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// SystemPath is the PATH of a job that has none.
const SystemPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// JobDir returns the job's directory, name, if it is one that HTCondor made
// for uid: execute/dir_N, or scratch below that.
func JobDir(execute, name string, uid int) (string, error) {
	if name == "" {
		return "", errors.New("no _CONDOR_SCRATCH_DIR")
	}
	execute, err := filepath.EvalSymlinks(execute)
	if err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", err
	}
	top := dir
	if filepath.Base(dir) == "scratch" {
		top = filepath.Dir(dir)
	}
	if filepath.Dir(top) != execute || !strings.HasPrefix(filepath.Base(top), "dir_") {
		return "", fmt.Errorf("%s is not a job's directory below %s", name, execute)
	}
	var st syscall.Stat_t
	if err := syscall.Lstat(dir, &st); err != nil {
		return "", err
	}
	if int(st.Uid) != uid || st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return "", fmt.Errorf("%s does not belong to uid %d", name, uid)
	}
	return dir, nil
}

// HomeEnv is what a job in dir finds in its environment in place of its
// own: dir as its home, tmp for temporary files, user as its name, and the
// proxy if there is one.
func HomeEnv(dir, tmp, user string, proxy int) map[string]string {
	set := map[string]string{"HOME": dir, "TMPDIR": tmp, "TMP": tmp, "TEMP": tmp, "USER": user, "LOGNAME": user, "CFFIXED_USER_HOME": dir}
	if proxy != 0 {
		url := "http://localhost:" + strconv.Itoa(proxy)
		for _, k := range []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
			set[k] = url
		}
	}
	return set
}

// JobEnv keeps what the job asked for in env but the variables of set, which
// it sets, and gives a job without a PATH SystemPath.
func JobEnv(env []string, set map[string]string) []string {
	var out []string
	path := false
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if _, ours := set[k]; ours || k == "PATH" && v == "" {
			continue
		}
		path = path || k == "PATH"
		out = append(out, kv)
	}
	if !path {
		out = append(out, "PATH="+SystemPath)
	}
	n := len(out)
	for k, v := range set {
		out = append(out, k+"="+v)
	}
	slices.Sort(out[n:])
	return out
}
