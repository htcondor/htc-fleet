package main

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	condorconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/htcondor/htc-fleet/internal/acl"
)

// The settings are HTCondor's configuration: etc/condor_config beside the
// directory that holds this program if there is one, else
// /etc/condor/condor_config, and the files these name. The environment is
// not read, so that a job cannot choose its own.
const (
	localConfig  = "etc/condor_config" // relative to the program's directory's parent
	systemConfig = "/etc/condor/condor_config"
	prefix       = "SEATBELT_"
)

// The network a job gets.
const (
	networkNone  = "none"
	networkProxy = "proxy"
	networkFull  = "full"
)

// htc-seatbelt's settings, and those of HTCondor that it reads.
var (
	knobSoftware = condorconfig.DefineList("SEATBELT_SOFTWARE", nil, condorconfig.Startup,
		"Directories of programs that every job may read and run.")
	knobGPU = condorconfig.DefineBool("SEATBELT_GPU", false, condorconfig.Startup,
		"Jobs may use the GPU.")
	knobNetwork = condorconfig.DefineString("SEATBELT_NETWORK", networkNone, condorconfig.Startup,
		"none, proxy or full.")
	knobProxyPort = condorconfig.DefineInt("SEATBELT_PROXY_PORT", 0, condorconfig.Startup,
		"With SEATBELT_NETWORK = proxy, the local port of the proxy.")
	knobSemaphores = condorconfig.DefineBool("SEATBELT_POSIX_SEMAPHORES", false, condorconfig.Startup,
		"Jobs may make POSIX named semaphores whose names begin with /mp-, as Python's multiprocessing does.")
	knobMaxProcesses = condorconfig.DefineInt("SEATBELT_MAX_PROCESSES", 512, condorconfig.Startup,
		"How many processes the job's account may have; 0 for no limit.")
	knobMaxOpenFiles = condorconfig.DefineInt("SEATBELT_MAX_OPEN_FILES", 4096, condorconfig.Startup,
		"How many files each process of a job may have open; 0 leaves the limit alone.")
	knobMemoryMB = condorconfig.DefineInt("SEATBELT_MEMORY_MB", 0, condorconfig.Startup,
		"The memory of the job's first process, in MB; 0 for no limit.")

	knobExecute = condorconfig.DefineString("EXECUTE", "", condorconfig.Startup,
		"The directory that holds jobs' directories.")
	knobDedicated = condorconfig.DefineString("DEDICATED_EXECUTE_ACCOUNT_REGEXP", "", condorconfig.Startup,
		"The accounts that run nothing but jobs.")
	knobCondorIDs = condorconfig.DefineString("CONDOR_IDS", "", condorconfig.Startup,
		"The uid and gid of HTCondor's own account.")
	knobWrapper = condorconfig.DefineString("USER_JOB_WRAPPER", "", condorconfig.Startup,
		"The program that the starter runs in place of each job.")
)

// HTCondor's settings for what the starter runs as the job's account
// without the wrapper.
const (
	knobSSH         = "ENABLE_SSH_TO_JOB"
	knobPrePost     = "STARTER_ALLOW_JOB_PRE_AND_POST_CMD"
	knobUserPlugins = "STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS"
)

// ours lists every setting of htc-seatbelt, for the check for misspellings.
var ours = []string{knobSoftware.Name(), knobGPU.Name(), knobNetwork.Name(), knobProxyPort.Name(),
	knobSemaphores.Name(), knobMaxProcesses.Name(), knobMaxOpenFiles.Name(), knobMemoryMB.Name()}

// settings is what the configuration says.
type settings struct {
	Software     []string
	GPU          bool
	Network      string
	ProxyPort    int
	Semaphores   bool
	MaxProcesses int
	MaxOpenFiles int
	MemoryMB     int

	Execute   string
	Dedicated *regexp.Regexp // the whole name must match
	CondorUID int            // -1 if CONDOR_IDS is not set
	Wrapper   string

	// Users are the SLOT<N>_USER settings, by name.
	Users map[string]string
	// Files are the files of settings and the directories they are in.
	Files []string
	// Owners are the accounts that own the program and its settings.
	Owners []uint32
}

// configFile is the root file of HTCondor's configuration for program.
func configFile(program string) (string, error) {
	local := filepath.Join(filepath.Dir(filepath.Dir(program)), localConfig)
	if _, err := os.Lstat(local); err == nil {
		return local, nil
	}
	if _, err := os.Lstat(systemConfig); err != nil {
		return "", fmt.Errorf("no HTCondor configuration at %s or %s", local, systemConfig)
	}
	return systemConfig, nil
}

// loadSettings reads HTCondor's configuration for program, whose path has
// no symbolic links. The process's environment must hold nothing of the job's.
func loadSettings(program string) (*settings, error) {
	root, err := configFile(program)
	if err != nil {
		return nil, err
	}
	cc, err := condorconfig.NewWithOptions(condorconfig.ConfigOptions{ConfigFile: root, NoEnvOverrides: true, Subsystem: "STARTER"})
	if err != nil {
		return nil, err
	}
	s, err := parse(cc)
	if err != nil {
		return nil, err
	}
	var st syscall.Stat_t
	if err := syscall.Stat(program, &st); err != nil {
		return nil, err
	}
	paths := append(cc.Files(), program)
	dirs, _ := cc.Get("LOCAL_CONFIG_DIR")
	for _, d := range condorconfig.SplitConfigList(dirs) {
		if _, err := os.Lstat(d); err == nil {
			paths = append(paths, d)
		}
	}
	if s.Files, s.Owners, err = trusted(paths, st.Uid); err != nil {
		return nil, err
	}
	return s, nil
}

// trusted refuses settings that others than root and owner can change: a
// file, a directory that holds one, or a directory above. It returns every
// file and directory checked, and their owners.
func trusted(paths []string, owner uint32) (checked []string, owners []uint32, err error) {
	seen := map[string]bool{}
	for _, p := range paths {
		p, err := filepath.EvalSymlinks(p)
		if err != nil {
			return nil, nil, err
		}
		for ; !seen[p]; p = filepath.Dir(p) {
			seen[p] = true
			info, err := os.Lstat(p)
			if err != nil {
				return nil, nil, err
			}
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return nil, nil, fmt.Errorf("refusing the settings in %s: no owner", p)
			}
			// Others may add to a sticky directory, but not change what is in it.
			sticky := info.IsDir() && info.Mode()&fs.ModeSticky != 0
			writable := info.Mode().Perm()&0o022 != 0 && !sticky
			if st.Uid != 0 && st.Uid != owner || writable {
				return nil, nil, fmt.Errorf("refusing the settings in %s: users other than root and the owner of htc-seatbelt can change it", p)
			}
			if err := acl.Check(p); err != nil {
				return nil, nil, fmt.Errorf("refusing the settings: %w", err)
			}
			checked = append(checked, p)
			if !slices.Contains(owners, st.Uid) {
				owners = append(owners, st.Uid)
			}
			if p == "/" {
				break
			}
		}
	}
	return checked, owners, nil
}

var slotUserRE = regexp.MustCompile(`^SLOT[0-9]+_USER$`)

// parse reads the settings from a configuration and refuses one that lets
// the starter run anything of a job's outside the wrapper.
func parse(cc *condorconfig.Config) (*settings, error) {
	var errs []string
	bad := func(name string, err error) {
		where := ""
		if o, ok := cc.Origin(name); ok && (o.Kind == condorconfig.OriginFile || o.Kind == condorconfig.OriginText) && o.Name != "" {
			where = fmt.Sprintf("%s:%d: ", o.Name, o.Line)
		}
		if raw, ok := cc.RawValue(name); ok {
			name += " = " + raw
		}
		errs = append(errs, fmt.Sprintf("%s%s: %v", where, name, err))
	}
	cc.SetKnobErrorHandler(func(k condorconfig.Knob, _ string, err error) { bad(k.Name(), err) })
	number := func(k condorconfig.IntKnob, most int64) int {
		n := k.Get(cc)
		if n < 0 || n > most {
			bad(k.Name(), fmt.Errorf("want a number from 0 to %d", most))
			return 0
		}
		return int(n)
	}
	s := &settings{
		Software:     knobSoftware.Get(cc),
		GPU:          knobGPU.Get(cc),
		Network:      strings.ToLower(strings.TrimSpace(knobNetwork.Get(cc))),
		ProxyPort:    number(knobProxyPort, math.MaxUint16),
		Semaphores:   knobSemaphores.Get(cc),
		MaxProcesses: number(knobMaxProcesses, math.MaxInt32),
		MaxOpenFiles: number(knobMaxOpenFiles, math.MaxInt32),
		MemoryMB:     number(knobMemoryMB, math.MaxInt32),
		Execute:      knobExecute.Get(cc),
		CondorUID:    -1,
		Wrapper:      knobWrapper.Get(cc),
		Users:        map[string]string{},
	}
	for upper, name := range cc.AssignedNames() {
		if strings.HasPrefix(upper, prefix) && !slices.Contains(ours, upper) {
			bad(name, errors.New("not a setting of htc-seatbelt"))
		}
		if slotUserRE.MatchString(upper) {
			s.Users[upper], _ = cc.Get(name)
		}
	}
	own := condorDirs(cc)
	for _, dir := range s.Software {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || strings.Count(dir, "/") < 2 {
			bad(knobSoftware.Name(), fmt.Errorf("%q is not a clean absolute path below a top directory", dir))
			continue
		}
		resolved := realPath(dir)
		for _, o := range own {
			if within(resolved, o.path) || within(o.path, resolved) {
				bad(knobSoftware.Name(), fmt.Errorf("%q overlaps HTCondor's %s, %s", dir, o.what, o.path))
				break
			}
		}
	}
	switch s.Network {
	case networkNone, networkFull:
		if s.ProxyPort != 0 {
			bad(knobProxyPort.Name(), fmt.Errorf("is for %s = %s", knobNetwork.Name(), networkProxy))
		}
	case networkProxy:
		if s.ProxyPort == 0 {
			bad(knobProxyPort.Name(), fmt.Errorf("must be set for %s = %s", knobNetwork.Name(), networkProxy))
		}
	default:
		bad(knobNetwork.Name(), fmt.Errorf("want %s, %s or %s", networkNone, networkProxy, networkFull))
	}
	if !filepath.IsAbs(s.Execute) {
		bad(knobExecute.Name(), errors.New("want an absolute path"))
	}
	if pattern := knobDedicated.Get(cc); pattern == "" {
		bad(knobDedicated.Name(), errors.New("must be set, to the accounts of the slots"))
	} else if re, err := regexp.Compile(`^(?:` + pattern + `)$`); err != nil {
		bad(knobDedicated.Name(), err)
	} else {
		s.Dedicated = re
	}
	if ids := knobCondorIDs.Get(cc); ids != "" {
		uid, _, _ := strings.Cut(ids, ".")
		if n, err := strconv.Atoi(strings.TrimSpace(uid)); err != nil || n < 0 {
			bad(knobCondorIDs.Name(), errors.New("want uid.gid"))
		} else {
			s.CondorUID = n
		}
	}
	unwrapped(cc, bad)

	slices.Sort(errs)
	if len(errs) > 0 {
		return nil, errors.New(strings.Join(slices.Compact(errs), "\n"))
	}
	return s, nil
}

// condorSettings name HTCondor's own directories and files: what it keeps
// of its pool, jobs and credentials. Its programs, below RELEASE_DIR, are
// not among them.
var condorSettings = []string{"LOCAL_DIR", "LOG", "LOCK", "RUN", "SPOOL", "EXECUTE",
	"SEC_TOKEN_DIRECTORY", "SEC_TOKEN_SYSTEM_DIRECTORY", "SEC_PASSWORD_DIRECTORY", "SEC_PASSWORD_FILE",
	"SEC_TOKEN_POOL_SIGNING_KEY_FILE", "SEC_CREDENTIAL_DIRECTORY_OAUTH", "SEC_CREDENTIAL_DIRECTORY_KRB"}

// ownDir is a directory or file of HTCondor's, with its symbolic links resolved.
type ownDir struct {
	what, path string
}

// condorDirs lists HTCondor's own directories and files: those that
// condorSettings name, each LOCAL_CONFIG_DIR, and the directory of each
// file of the configuration.
func condorDirs(cc *condorconfig.Config) []ownDir {
	var own []ownDir
	add := func(what, p string) {
		if !filepath.IsAbs(p) {
			return
		}
		if r := realPath(filepath.Clean(p)); r != "/" {
			own = append(own, ownDir{what, r})
		}
	}
	for _, name := range condorSettings {
		if v, ok := cc.Get(name); ok {
			add(name, strings.TrimSpace(v))
		}
	}
	dirs, _ := cc.Get("LOCAL_CONFIG_DIR")
	for _, d := range condorconfig.SplitConfigList(dirs) {
		add("LOCAL_CONFIG_DIR", d)
	}
	for _, f := range cc.Files() {
		add("configuration", filepath.Dir(f))
	}
	return own
}

// realPath is p with its symbolic links resolved, such as /var to
// /private/var, also those that lead to what does not exist yet.
func realPath(p string) string {
	done, todo := "/", strings.Split(p, "/")
	for hops := 0; len(todo) > 0; {
		name := todo[0]
		todo = todo[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			done = filepath.Dir(done)
			continue
		}
		next := filepath.Join(done, name)
		target, err := os.Readlink(next)
		if err != nil { // not a link, or not there
			done = next
			continue
		}
		if hops++; hops > 40 {
			return p
		}
		if filepath.IsAbs(target) {
			done = "/"
		}
		todo = append(strings.Split(target, "/"), todo...)
	}
	return done
}

// within says whether path a is b or below it. Case does not count, as
// on the Mac's volumes by default.
func within(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	return a == b || strings.HasPrefix(a, strings.TrimSuffix(b, "/")+"/")
}

// unwrapped refuses settings with which the starter runs a job's code as
// the job's account, but without the wrapper.
func unwrapped(cc *condorconfig.Config, bad func(string, error)) {
	if v, _ := cc.Get(knobSSH); !isFalse(v) {
		bad(knobSSH, errors.New("must be False: the starter runs condor_ssh_to_job's setup outside the wrapper"))
	}
	if v, _ := cc.Get(knobPrePost); strings.TrimSpace(v) != "" && !isFalse(v) {
		bad(knobPrePost, errors.New("must be False: the starter runs a job's pre and post commands outside the wrapper"))
	}
	if v, _ := cc.Get(knobUserPlugins); !disablesPlugins(v) {
		bad(knobUserPlugins, errors.New("must be True: the starter runs a job's own transfer plugins outside the wrapper"))
	}
}

// isFalse says whether v is the boolean False, and not an expression whose
// value depends on the job.
func isFalse(v string) bool {
	b, ok := condorconfig.StringIsBooleanParam(strings.TrimSpace(v))
	return ok && !b
}

// disablesPlugins says whether v, as the starter reads
// STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS, keeps every job's own
// plugins from running: True or a positive number.
func disablesPlugins(v string) bool {
	v = strings.TrimSpace(v)
	if b, ok := condorconfig.StringIsBooleanParam(v); ok {
		return b
	}
	n, err := strconv.Atoi(v)
	return err == nil && n > 0
}
