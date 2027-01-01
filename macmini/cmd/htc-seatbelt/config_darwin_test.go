package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	condorconfig "github.com/htcondor/golang-htcondor/config"
)

// required is the least configuration with which jobs run.
const required = `EXECUTE = /private/var/condor/execute
DEDICATED_EXECUTE_ACCOUNT_REGEXP = slot[0-9]+
ENABLE_SSH_TO_JOB = False
STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS = True
`

// parseText reads the settings from configuration text, as from a file named site.
func parseText(t *testing.T, text string) (*settings, error) {
	t.Helper()
	cc, err := condorconfig.NewFromReaderWithOptions(strings.NewReader(""), condorconfig.ConfigOptions{NoEnvOverrides: true, Subsystem: "STARTER"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cc.ReadSource("site", strings.NewReader(text+"\n")); err != nil {
		return nil, err
	}
	return parse(cc)
}

func TestDefaults(t *testing.T) {
	s, err := parseText(t, required)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Software) != 0 || s.GPU || s.Network != networkNone || s.ProxyPort != 0 || s.Semaphores ||
		s.MaxProcesses != 512 || s.MaxOpenFiles != 4096 || s.MemoryMB != 0 || s.CondorUID != -1 {
		t.Errorf("defaults: %+v", s)
	}
	if s.Execute != "/private/var/condor/execute" || !s.Dedicated.MatchString("slot1") {
		t.Errorf("HTCondor's settings: %+v", s)
	}
}

func TestSettings(t *testing.T) {
	for text, check := range map[string]func(*settings) bool{
		"SEATBELT_SOFTWARE = /opt/sw":              func(s *settings) bool { return slices.Equal(s.Software, []string{"/opt/sw"}) },
		"SEATBELT_SOFTWARE = /opt/a, /usr/local/b": func(s *settings) bool { return slices.Equal(s.Software, []string{"/opt/a", "/usr/local/b"}) },
		"SEATBELT_GPU = true":                      func(s *settings) bool { return s.GPU },
		"SEATBELT_NETWORK = Full":                  func(s *settings) bool { return s.Network == networkFull },
		"SEATBELT_NETWORK = proxy\nSEATBELT_PROXY_PORT = 3128": func(s *settings) bool {
			return s.Network == networkProxy && s.ProxyPort == 3128
		},
		"SEATBELT_POSIX_SEMAPHORES = True":                   func(s *settings) bool { return s.Semaphores },
		"SEATBELT_MAX_PROCESSES = 0":                         func(s *settings) bool { return s.MaxProcesses == 0 },
		"SEATBELT_MAX_OPEN_FILES = 2 * 1024":                 func(s *settings) bool { return s.MaxOpenFiles == 2048 },
		"SEATBELT_MEMORY_MB = 8 * 1024":                      func(s *settings) bool { return s.MemoryMB == 8192 },
		"CONDOR_IDS = 300.300":                               func(s *settings) bool { return s.CondorUID == 300 },
		"SLOT1_USER = slot1\nslot2_user = slot2":             func(s *settings) bool { return s.Users["SLOT1_USER"] == "slot1" && s.Users["SLOT2_USER"] == "slot2" },
		"STARTER.SEATBELT_GPU = True":                        func(s *settings) bool { return s.GPU },
		"STARTER_ALLOW_JOB_PRE_AND_POST_CMD = false":         func(*settings) bool { return true },
		"STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS = 2": func(*settings) bool { return true },
		"DEDICATED_EXECUTE_ACCOUNT_REGEXP = a|b":             func(s *settings) bool { return s.Dedicated.MatchString("a") && !s.Dedicated.MatchString("ab") },
		"USER_JOB_WRAPPER = /opt/htc-seatbelt/bin/htc-seatbelt": func(s *settings) bool {
			return s.Wrapper == "/opt/htc-seatbelt/bin/htc-seatbelt"
		},
	} {
		s, err := parseText(t, required+text)
		if err != nil {
			t.Errorf("%s: %v", text, err)
		} else if !check(s) {
			t.Errorf("%s: %+v", text, s)
		}
	}
}

// A setting that would let the starter run a job's code outside the
// wrapper, or a wrong value, refuses every job, and says where it is.
func TestWrongSettings(t *testing.T) {
	without := func(name string) string {
		return regexp.MustCompile(`(?m)^`+name+` = .*\n`).ReplaceAllString(required, "")
	}
	for text, want := range map[string]string{
		without("ENABLE_SSH_TO_JOB"):                                        "ENABLE_SSH_TO_JOB = true: must be False",
		required + "ENABLE_SSH_TO_JOB = True":                               "site:5: ENABLE_SSH_TO_JOB = True: must be False",
		required + "ENABLE_SSH_TO_JOB = TARGET.Owner == \"x\"":              "ENABLE_SSH_TO_JOB",
		required + "STARTER_ALLOW_JOB_PRE_AND_POST_CMD = True":              "STARTER_ALLOW_JOB_PRE_AND_POST_CMD = True: must be False",
		required + "STARTER_ALLOW_JOB_PRE_AND_POST_CMD = MY.x":              "STARTER_ALLOW_JOB_PRE_AND_POST_CMD",
		without("STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS"):           "STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS: must be True",
		required + "STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS = False": "STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS = False: must be True",
		required + "STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS = 0":     "must be True",
		without("DEDICATED_EXECUTE_ACCOUNT_REGEXP"):                         "DEDICATED_EXECUTE_ACCOUNT_REGEXP: must be set",
		required + "DEDICATED_EXECUTE_ACCOUNT_REGEXP = slot(":               "DEDICATED_EXECUTE_ACCOUNT_REGEXP = slot(",
		required + "EXECUTE = execute":                                      "EXECUTE = execute: want an absolute path",
		required + "SEATBELT_GPU = maybe":                                   "SEATBELT_GPU = maybe",
		required + "SEATBELT_NETWORK = some":                                "SEATBELT_NETWORK = some: want none, proxy or full",
		required + "SEATBELT_NETWORK = proxy":                               "SEATBELT_PROXY_PORT: must be set",
		required + "SEATBELT_PROXY_PORT = 3128":                             "SEATBELT_PROXY_PORT = 3128: is for SEATBELT_NETWORK = proxy",
		required + "SEATBELT_NETWORK = proxy\nSEATBELT_PROXY_PORT = 70000":  "want a number from 0 to 65535",
		required + "SEATBELT_MAX_PROCESSES = -1":                            "SEATBELT_MAX_PROCESSES = -1",
		required + "SEATBELT_MEMORY_MB = lots":                              "SEATBELT_MEMORY_MB = lots",
		required + "SEATBELT_SOFTWARE = opt/sw":                             "SEATBELT_SOFTWARE",
		required + "SEATBELT_SOFTWARE = /opt":                               "below a top directory",
		required + "SEATBELT_SOFTWARE = /opt/a/../b":                        "SEATBELT_SOFTWARE",
		required + "SEATBELT_SOFTWRE = /opt/sw":                             "SEATBELT_SOFTWRE = /opt/sw: not a setting of htc-seatbelt",
		required + "CONDOR_IDS = condor":                                    "CONDOR_IDS = condor: want uid.gid",
	} {
		_, err := parseText(t, text)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %s", text, err, want)
		}
	}
}

// writeFile writes a file with exactly mode, whatever the umask.
func writeFile(t *testing.T, name, text string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(name, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, mode); err != nil {
		t.Fatal(err)
	}
}

// installed is a program with HTCondor's configuration beside it.
func installed(t *testing.T, text string) (program, etc string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	program, etc = filepath.Join(dir, "bin", "htc-seatbelt"), filepath.Join(dir, "etc")
	for _, d := range []string{filepath.Dir(program), filepath.Join(etc, "config.d")} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // as installed
			t.Fatal(err)
		}
	}
	writeFile(t, program, "", 0o755)
	writeFile(t, filepath.Join(etc, "condor_config"), text+"LOCAL_CONFIG_DIR = "+filepath.Join(etc, "config.d")+"\n", 0o644)
	return program, etc
}

func TestLoadFollowsTheConfigDirectory(t *testing.T) {
	program, etc := installed(t, required)
	writeFile(t, filepath.Join(etc, "config.d", "50-seatbelt"), "SEATBELT_GPU = True\nSEATBELT_SOFTWARE = /opt/sw\n", 0o644)
	// What a job sets in its environment does not count.
	t.Setenv("CONDOR_CONFIG", "/dev/null")
	t.Setenv("_CONDOR_SEATBELT_NETWORK", "full")
	s, err := loadSettings(program)
	if err != nil {
		t.Fatal(err)
	}
	if !s.GPU || !slices.Equal(s.Software, []string{"/opt/sw"}) || s.Network != networkNone {
		t.Errorf("%+v", s)
	}
	if !slices.Contains(s.Owners, uint32(os.Getuid())) || !slices.Contains(s.Files, filepath.Join(etc, "config.d", "50-seatbelt")) { //nolint:gosec // a uid
		t.Errorf("owners %v, files %v", s.Owners, s.Files)
	}
}

// Settings that others can change are refused: a file, its directory, a
// directory above, or the program's.
func TestSettingsMustBeOurs(t *testing.T) {
	for _, what := range []string{"etc/condor_config", "etc/config.d/50-seatbelt", "etc/config.d", "etc", "bin/htc-seatbelt", "bin", ""} {
		for _, how := range []string{"g+w", "o+w", "+a everyone allow write"} {
			program, etc := installed(t, required)
			writeFile(t, filepath.Join(etc, "config.d", "50-seatbelt"), "SEATBELT_GPU = True\n", 0o644)
			top := filepath.Dir(etc)
			if _, err := loadSettings(program); err != nil {
				t.Fatal(err)
			}
			flag, rest, _ := strings.Cut(how, " ")
			args := []string{flag, filepath.Join(top, what)}
			if rest != "" {
				args = []string{flag, rest, filepath.Join(top, what)}
			}
			command(t, "/bin/chmod", args...)
			if _, err := loadSettings(program); err == nil || !strings.Contains(err.Error(), "refusing the settings") {
				t.Errorf("%q %s: %v", what, how, err)
			}
		}
	}
	// A sticky directory of root's is not, nor a file of root's.
	if _, _, err := trusted([]string{"/private/tmp", "/private/etc/hosts"}, 12345); err != nil {
		t.Error(err)
	}
	// One that belongs to neither root nor the program's owner is.
	if os.Getuid() != 0 {
		if _, _, err := trusted([]string{t.TempDir()}, 12345); err == nil {
			t.Error("a directory of another's was accepted")
		}
	}
}

func TestTheConfigurationIsFound(t *testing.T) {
	program, etc := installed(t, required)
	if got, err := configFile(program); err != nil || got != filepath.Join(etc, "condor_config") {
		t.Errorf("%s %v", got, err)
	}
	if err := os.Remove(filepath.Join(etc, "condor_config")); err != nil {
		t.Fatal(err)
	}
	got, err := configFile(program)
	if _, serr := os.Stat(systemConfig); serr == nil && (err != nil || got != systemConfig) || serr != nil && err == nil {
		t.Errorf("without one beside it: %s %v", got, err)
	}
}

// SEATBELT_SOFTWARE refuses a directory that is one of HTCondor's own, is
// inside one or holds one, however the path is spelled.
func TestSoftwareIsNotHTCondors(t *testing.T) {
	const condor = `LOCAL_DIR = /private/var/htc-test
LOG = /opt/htc-test-log
SPOOL = /var/spool/htc-test
SEC_TOKEN_SYSTEM_DIRECTORY = /etc/htc-test/tokens.d
SEC_PASSWORD_FILE = /opt/htc-test-pw/POOL
SEC_CREDENTIAL_DIRECTORY_OAUTH = /opt/htc-test-creds
LOCAL_CONFIG_DIR = /opt/htc-test-config/config.d
RELEASE_DIR = /opt/htc-test-release
`
	link := filepath.Join(t.TempDir(), "sw")
	if err := os.Symlink("/var/spool/htc-test/jobs", link); err != nil {
		t.Fatal(err)
	}
	for sw, what := range map[string]string{
		"/private/var/htc-test":             "LOCAL_DIR",
		"/var/htc-test":                     "LOCAL_DIR",
		"/Private/Var/HTC-Test":             "LOCAL_DIR",
		"/private/var":                      "LOCAL_DIR",
		"/var/htc-test/spool":               "LOCAL_DIR",
		"/opt/htc-test-log/old":             "LOG",
		"/private/var/spool/htc-test":       "SPOOL",
		"/var/spool":                        "SPOOL",
		"/private/var/condor/execute/dir_1": "EXECUTE",
		"/var/condor":                       "EXECUTE",
		"/etc/htc-test":                     "SEC_TOKEN_SYSTEM_DIRECTORY",
		"/private/etc/htc-test/tokens.d":    "SEC_TOKEN_SYSTEM_DIRECTORY",
		"/opt/htc-test-pw":                  "SEC_PASSWORD_FILE",
		"/opt/htc-test-creds/alice":         "SEC_CREDENTIAL_DIRECTORY_OAUTH",
		"/opt/htc-test-config":              "LOCAL_CONFIG_DIR",
		link:                                "SPOOL",
	} {
		_, err := parseText(t, required+condor+"SEATBELT_SOFTWARE = /opt/sw, "+sw)
		if err == nil || !strings.Contains(err.Error(), "SEATBELT_SOFTWARE") || !strings.Contains(err.Error(), "overlaps HTCondor's "+what) {
			t.Errorf("%s: %v, want it to overlap %s", sw, err, what)
		}
	}
	// Beside them, and HTCondor's programs, are not its own.
	for _, sw := range []string{"/opt/sw", "/private/var/htc-testing", "/var/condor-sw", "/opt/htc-test-release", "/opt/htc-test-release/bin"} {
		if _, err := parseText(t, required+condor+"SEATBELT_SOFTWARE = "+sw); err != nil {
			t.Errorf("%s: %v", sw, err)
		}
	}
}

// The directories of the files of the configuration are HTCondor's too.
func TestSoftwareIsNotTheConfiguration(t *testing.T) {
	for _, sw := range []string{"etc", "etc/config.d", ""} {
		program, etc := installed(t, required)
		dir := filepath.Join(filepath.Dir(etc), sw)
		writeFile(t, filepath.Join(etc, "config.d", "50-seatbelt"), "SEATBELT_SOFTWARE = "+dir+"\n", 0o644)
		if _, err := loadSettings(program); err == nil || !strings.Contains(err.Error(), "overlaps HTCondor's") {
			t.Errorf("%s: %v", dir, err)
		}
	}
	program, etc := installed(t, required)
	writeFile(t, filepath.Join(etc, "config.d", "50-seatbelt"), "SEATBELT_SOFTWARE = "+filepath.Join(filepath.Dir(etc), "sw")+"\n", 0o644)
	if _, err := loadSettings(program); err != nil {
		t.Errorf("beside the configuration: %v", err)
	}
}

func TestRealPath(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"up": "../x/y", "loop": "loop", "abs": "/etc/ssl"} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	parent := filepath.Dir(dir)
	for p, want := range map[string]string{
		"/var/db/../tmp/a":                 "/private/var/tmp/a",
		"/tmp/none/b":                      "/private/tmp/none/b",
		filepath.Join(dir, "up", "z"):      filepath.Join(parent, "x", "y", "z"),
		filepath.Join(dir, "abs", "cert"):  "/private/etc/ssl/cert",
		filepath.Join(dir, "loop", "more"): filepath.Join(dir, "loop", "more"),
	} {
		if got := realPath(p); got != want {
			t.Errorf("%s: %s, want %s", p, got, want)
		}
	}
}
