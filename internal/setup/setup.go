// Package setup puts the agent on a machine and takes it off again.
package setup

import (
	"cmp"
	"context"
	_ "embed" // for the units
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/agent"
	"github.com/htcondor/htc-fleet/internal/selinux"
	"github.com/htcondor/htc-fleet/version"
)

//go:embed htc-zygote.service
var service string

//go:embed htc.slice
var slice string

//go:embed guard
var guard string

const (
	serviceUnit = "htc-zygote.service"
	sliceUnit   = "htc.slice"

	// localDir, in paths_*.go, belongs to the installer script's kind of
	// installation. The agent may write there, to update itself.
	localBinary  = localDir + "/htc-zygote"
	localGuard   = localDir + "/guard"
	localReceipt = localDir + "/installed"
	localCommand = "/usr/local/sbin/htc-zygote" // a link to localBinary
	localUnits   = "/etc/systemd/system"

	// legacyDir is where earlier versions of the installer put the program
	// on Linux. SELinux labels files there as libraries, and the agent ran
	// as init_t.
	legacyDir     = "/usr/local/lib/htc-zygote"
	legacyBinary  = legacyDir + "/htc-zygote"
	legacyReceipt = legacyDir + "/installed"

	// PackagedBinary is where a package puts the program.
	PackagedBinary = "/usr/sbin/htc-zygote"
	packagedUnits  = "/usr/lib/systemd/system"
)

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ownedByPackage asks the package managers on this machine whether a file is
// theirs. If one cannot answer, the file counts as owned.
func ownedByPackage(ctx context.Context, path string) bool {
	if onMac {
		return pkgutilOwns(ctx, path)
	}
	for _, query := range [][]string{{"dpkg-query", "--search", path}, {"rpm", "--query", "--file", path}} {
		if _, err := exec.LookPath(query[0]); err != nil {
			continue
		}
		err := exec.CommandContext(ctx, query[0], query[1:]...).Run() //nolint:gosec // fixed commands
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			continue // not found
		}
		return true
	}
	return false
}

// host is the machine that setup changes. Paths are as the machine names
// them; root, which tests set, goes before each when a file is touched.
type host struct {
	root      string
	self      func() (string, error)
	owned     func(ctx context.Context, path string) bool
	format    func(ctx context.Context, path string) string // the kind of package that owns a file, or ""
	systemctl func(ctx context.Context, args ...string) error
	// relabel gives files the labels of the machine's SELinux policy, if
	// SELinux is on.
	relabel func(ctx context.Context, paths ...string) error
	// write puts a file in place in one step, and makes sure it is on disk.
	write func(path string, data []byte, mode fs.FileMode) error
	// try runs a program to see that it can run here.
	try func(ctx context.Context, path string) error
	// execStart is what systemd, with the units it has loaded, runs to start
	// a unit.
	execStart func(ctx context.Context, unit string) (string, error)

	// On a Mac launchd runs the agent, and only root may be able to change
	// the program.
	mac       bool
	launchctl func(ctx context.Context, args ...string) error
	rootOnly  func(path string) error
}

var machine = &host{self: os.Executable, owned: ownedByPackage, format: packageFormatOf, systemctl: systemctl,
	relabel: restorecon, write: replace, try: tryProgram, execStart: loadedExecStart,
	mac: onMac, launchctl: launchctl, rootOnly: agent.CheckOwnedByRoot}

func (h *host) path(p string) string { return filepath.Join(h.root, p) }

func (h *host) exists(p string) bool { return exists(h.path(p)) }

// legacy reports whether an earlier version of the installer left files in
// legacyDir. The link that installLocally leaves there does not count.
func (h *host) legacy() bool {
	if h.mac {
		return false
	}
	entries, err := os.ReadDir(h.path(legacyDir))
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	return err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(legacyBinary) || entries[0].Type()&fs.ModeSymlink == 0
}

// inLegacy reports whether a program is in legacyDir.
func inLegacy(path string) bool { return strings.HasPrefix(path, legacyDir+"/") }

// Packaged reports whether a package looks after this installation.
func Packaged(ctx context.Context) bool { return machine.packaged(ctx) }

func (h *host) packaged(ctx context.Context) bool {
	unit := filepath.Join(packagedUnits, serviceUnit)
	if h.mac {
		unit = daemonPlist
	}
	self, err := h.self()
	return err != nil || h.owned(ctx, self) || h.exists(unit) && h.owned(ctx, unit)
}

// local reports whether the installer's kind of installation, or a unit of
// it, is here.
func (h *host) local() bool {
	if h.mac { // the package's program is at localBinary too
		return h.exists(localReceipt)
	}
	return h.exists(localReceipt) || h.exists(localBinary) || h.exists(filepath.Join(localUnits, serviceUnit)) || h.legacy()
}

// SelfUpdate says whether this program may replace itself. On a Mac only a
// package replaces it, and on Linux a package that looks after it: the agent
// installs one if the machine's owner turns that on in the service, or
// ZYGOTE_SELF_UPDATE is True here, unless it is False here. Where the agent
// cannot install the package, the package manager is left to upgrade it.
func SelfUpdate(ctx context.Context, cfg *agent.Config) string {
	if onMac {
		return packageSelfUpdate(cfg)
	}
	if Packaged(ctx) {
		if PackageFormat(ctx) != "" {
			return packageSelfUpdate(cfg)
		}
		return api.SelfUpdatePackage
	}
	self, err := os.Executable()
	// Only an installation by Install has the guard, and only systemd runs it.
	if err != nil || !machine.byInstaller(self) || os.Getenv("NOTIFY_SOCKET") == "" {
		return api.SelfUpdateOff
	}
	if cfg.SelfUpdate != nil && !*cfg.SelfUpdate {
		return api.SelfUpdateOff
	}
	return api.SelfUpdateOn
}

// byInstaller reports whether a program is that of an installation by
// Install, now or by an earlier version, beside the guard.
func (h *host) byInstaller(self string) bool {
	return self == localBinary && h.exists(localReceipt) || !h.mac && self == legacyBinary && h.exists(legacyReceipt)
}

// Stale says what to do if an update of the program needs files around it that
// it did not bring along. It is empty if nothing needs to be done.
func Stale() string { return machine.stale() }

func (h *host) stale() string {
	if h.legacy() {
		return fmt.Sprintf("%s is from an earlier version: the program belongs in %s; run the installer again", legacyDir, localDir)
	}
	if !h.exists(localReceipt) {
		return ""
	}
	for path, text := range localFiles(h.mac) {
		if data, err := os.ReadFile(h.path(path)); err != nil || string(data) != text {
			return fmt.Sprintf("version %s is in use, but %s is from another version; run the installer again", version.Version, path)
		}
	}
	return ""
}

// Refresh rewrites the unit, slice and guard of an installation by the
// installer as this version has them, and has systemd read them again. The
// program stays as it is, unless it is in legacyDir: then it moves to
// localDir, running or not, and legacyDir goes. A package's files are left to
// the package manager.
func Refresh(ctx context.Context) error { return machine.refresh(ctx) }

func (h *host) refresh(ctx context.Context) error {
	switch {
	case h.mac:
		return errors.New("on a Mac the package puts the files in place")
	case !h.exists(localReceipt) && !h.exists(legacyReceipt):
		return errors.New("htc-zygote was not put in place by the installer")
	case h.packaged(ctx):
		return errors.New("a package looks after this installation")
	}
	self, err := h.self()
	if err != nil {
		return err
	}
	// From legacyDir the program moves, even if a move that was cut short
	// left the receipt.
	if !h.exists(localReceipt) || inLegacy(self) {
		if err := h.moveProgram(ctx, self); err != nil {
			return err
		}
		// Before the units: without the receipt, the program in localDir
		// would not update itself.
		if err := errors.Join(h.receipt(), h.link()); err != nil {
			return err
		}
	}
	if err := h.writeLocalFiles(false); err != nil {
		return err
	}
	// The unit names localDir from here on, and nothing runs from
	// legacyDir once the agent starts again. Until systemd has read it,
	// legacyDir stays.
	if err := h.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	return h.removeLegacy()
}

// moveProgram copies the program, which runs from legacyDir, to localDir, with
// what is known of an update that did not work, and labels them. The copy runs
// once before it takes its place; if it does not run, localBinary is left as
// it was.
func (h *host) moveProgram(ctx context.Context, self string) error {
	if !inLegacy(self) {
		return fmt.Errorf("%s is not the program in %s", self, legacyDir)
	}
	trial := filepath.Join(localDir, ".moving")
	if err := h.copy(self, trial, 0o755); err != nil {
		return err
	}
	h.label(ctx)
	if err := h.try(ctx, h.path(trial)); err != nil {
		return errors.Join(fmt.Errorf("the program does not run from %s: %w", localDir, err), os.Remove(h.path(trial)))
	}
	if err := os.Rename(h.path(trial), h.path(localBinary)); err != nil {
		return err
	}
	if err := syncDir(h.path(localDir)); err != nil {
		return err
	}
	for _, name := range []string{"failed", "progress"} {
		err := h.copy(filepath.Join(legacyDir, "update", name), filepath.Join(localDir, "update", name), 0o600)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// label gives localHome the labels of the SELinux policy. Files take the
// label of the directory they are made in, usr_t below /opt, from which
// systemd starts the agent in its domain as well; the policy has bin_t for
// localDir. Those made later take localDir's.
func (h *host) label(ctx context.Context) {
	if h.mac {
		return
	}
	if err := h.relabel(ctx, h.path(localHome)); err != nil {
		fmt.Fprintf(os.Stderr, "htc-zygote: warning: could not give %s the labels of SELinux's policy: %v\n", localHome, err)
	}
}

// removeLegacy deletes what earlier versions of the installer left.
func (h *host) removeLegacy() error {
	if h.mac {
		return nil
	}
	return os.RemoveAll(h.path(legacyDir))
}

// copy copies a file in one step.
func (h *host) copy(from, to string, mode fs.FileMode) error {
	data, err := os.ReadFile(h.path(from))
	if err != nil {
		return err
	}
	return h.write(h.path(to), data, mode)
}

// tryProgram runs a program just to see that it can run.
func tryProgram(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").CombinedOutput() //nolint:gosec // a copy of this program
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// RefreshLimit is how long RefreshOutside waits.
const RefreshLimit = 2 * time.Minute

// RefreshOutside has systemd run Refresh, from program, which is the agent's,
// outside the agent's service, which may not write the units. The start of a
// oneshot service ends with it, so this waits for it. With --wait or --pipe,
// systemd-run would talk to systemd through D-Bus, which a machine may not
// have; as root without them, it uses systemd's own socket.
func RefreshOutside(ctx context.Context, program string) error {
	ctx, cancel := context.WithTimeout(ctx, RefreshLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemd-run", "--quiet", "--collect", //nolint:gosec // fixed arguments and our own program
		"--service-type=oneshot", "--description=Rewrites the units of htc-zygote", program, "refresh-install").CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// units returns the content of the unit files. With the guard, an update may
// be on trial, and stop-jobs is not run from a program that has yet to prove
// itself.
func units(binary, guardLine, writable string) map[string]string {
	stopJobs := binary + " stop-jobs"
	if guardLine != "" {
		stopJobs = "/bin/sh -c 'test -e " + filepath.Join(filepath.Dir(binary), "update", "trial") + " || exec " + stopJobs + "'"
	}
	return map[string]string{
		serviceUnit: strings.NewReplacer("@BINARY@", binary, "@GUARD@", guardLine, "@WRITABLE@", writable, "@STOPJOBS@", stopJobs).Replace(service),
		sliceUnit:   slice,
	}
}

func localFiles(mac bool) map[string]string {
	if mac {
		return map[string]string{daemonPlist: daemonFile()}
	}
	files := map[string]string{localGuard: guard}
	for name, text := range units(localBinary, "ExecStartPre=/bin/sh "+localGuard+"\n", "ReadWritePaths="+localDir+"\n") {
		files[filepath.Join(localUnits, name)] = text
	}
	return files
}

// localPaths are the paths of localFiles in the order they are written: the
// service, last, names the others.
func localPaths(mac bool) []string {
	if mac {
		return []string{daemonPlist}
	}
	return []string{localGuard, filepath.Join(localUnits, sliceUnit), filepath.Join(localUnits, serviceUnit)}
}

// writeLocalFiles writes localFiles in order.
func (h *host) writeLocalFiles(mac bool) error {
	files := localFiles(mac)
	for _, path := range localPaths(mac) {
		if err := h.write(h.path(path), []byte(files[path]), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// replace writes a file in one step, and makes sure that it, and its new name,
// are on disk.
func replace(path string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // system directories
		return err
	}
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // our own paths, or the directory that package-files is given
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(path string) error {
	d, err := os.Open(path) //nolint:gosec // our own directory
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// PackageFiles writes below root the files that a package owns, apart from
// the program: PackagedBinary, or on a Mac localBinary.
func PackageFiles(root string) error {
	if onMac {
		return replace(filepath.Join(root, daemonPlist), []byte(daemonFile()), 0o644)
	}
	for name, text := range units(PackagedBinary, "", "") {
		if err := replace(filepath.Join(root, packagedUnits, name), []byte(text), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// command is the link to localBinary that people type.
func (h *host) command() string {
	if h.mac {
		return macCommand
	}
	return localCommand
}

// installLocally puts this program and what belongs to it in place.
func (h *host) installLocally(ctx context.Context) error {
	self, err := h.self()
	if err != nil {
		return err
	}
	// A person has decided, so whatever an update was doing is over.
	if err := os.RemoveAll(h.path(filepath.Join(localDir, "update"))); err != nil {
		return err
	}
	if self != localBinary {
		if err := h.copy(self, localBinary, 0o755); err != nil {
			return err
		}
	}
	h.label(ctx)
	if err := errors.Join(h.receipt(), h.link()); err != nil {
		return err
	}
	if err := h.writeLocalFiles(h.mac); err != nil {
		return err
	}
	return h.retireLegacy()
}

// link makes the command that people type a link to localBinary.
func (h *host) link() error {
	command := h.path(h.command())
	if err := os.MkdirAll(filepath.Dir(command), 0o755); err != nil { //nolint:gosec // a system directory
		return err
	}
	if err := os.Symlink(localBinary, command+".new"); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := os.Rename(command+".new", command); err != nil {
		return err
	}
	return syncDir(filepath.Dir(command))
}

// receipt notes that the installer put this version in place.
func (h *host) receipt() error {
	return h.write(h.path(localReceipt), []byte(version.Version+"\n"), 0o644)
}

// retireLegacy deletes what an earlier version of the installer left. If its
// program was there, a link to localBinary takes its place: the agent that
// runs from there starts the program anew when it is reloaded, and this
// program then has systemd start it again from localDir.
func (h *host) retireLegacy() error {
	if h.mac {
		return nil
	}
	info, err := os.Lstat(h.path(legacyBinary))
	running := err == nil && info.Mode().IsRegular()
	if err := h.removeLegacy(); err != nil || !running {
		return err
	}
	if err := os.MkdirAll(h.path(legacyDir), 0o755); err != nil { //nolint:gosec // a system directory
		return err
	}
	return os.Symlink(localBinary, h.path(legacyBinary))
}

// Moved reports whether this program runs from legacyDir, or was started from
// there, while systemd, as it has the unit loaded, now starts it from
// localDir. It must then be started again, which takes it out of init_t under
// SELinux. A unit on disk that systemd has not read does not count: systemd
// would start the program from legacyDir again.
func Moved(ctx context.Context, self, argv0 string) (bool, error) {
	return machine.moved(ctx, self, argv0)
}

func (h *host) moved(ctx context.Context, self, argv0 string) (bool, error) {
	if h.mac || !inLegacy(self) && !inLegacy(argv0) || !h.exists(localBinary) {
		return false, nil
	}
	start, err := h.execStart(ctx, serviceUnit)
	if err != nil {
		return false, err
	}
	return strings.Contains(start, "path="+localBinary+" ;"), nil
}

// loadedExecStart asks systemd what it runs to start a unit. The answer is
// like "ExecStart={ path=/usr/sbin/htc-zygote ; argv[]=... }".
func loadedExecStart(ctx context.Context, unit string) (string, error) {
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--property=ExecStart", unit).CombinedOutput() //nolint:gosec // fixed arguments
	if err != nil {
		return "", fmt.Errorf("systemctl show %s: %w: %s", unit, err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// removeLocal deletes the installer's kind of installation: the program, its
// command, guard and units. The settings, state and enrollment stay.
func (h *host) removeLocal() error {
	var errs []error
	for path := range localFiles(h.mac) {
		errs = append(errs, os.RemoveAll(h.path(path)))
	}
	return errors.Join(append(errs, os.RemoveAll(h.path(h.command())), os.RemoveAll(h.path(localHome)), h.removeLegacy())...)
}

// plan is what Install does with the programs.
type plan int

const (
	planLocal        plan = iota // put this program in place, as the installer does
	planPackaged                 // use the package's
	planReplaceLocal             // use the package's, and remove the installer's
)

// plan decides, before anything is written, what Install does.
func (h *host) plan(ctx context.Context) (plan, error) {
	if !h.packaged(ctx) {
		return planLocal, nil
	}
	self, err := h.self()
	switch {
	case err == nil && h.owned(ctx, self) && h.local():
		return planReplaceLocal, nil
	case err == nil && h.owned(ctx, self):
		return planPackaged, nil
	case err == nil && (strings.HasPrefix(self, localDir+"/") || inLegacy(self)) && h.exists(PackagedBinary) && h.owned(ctx, PackagedBinary):
		return 0, fmt.Errorf("htc-zygote is also installed as a package. Run the same command as sudo %s install: "+
			"it replaces this installation with the package's, and keeps the machine's enrollment", PackagedBinary)
	}
	return 0, errors.New("htc-zygote was installed as a package; upgrade it with the package manager")
}

// apply puts the programs in place as p says, and starts the agent.
func (h *host) apply(ctx context.Context, p plan) error {
	if h.mac {
		return h.applyOnMac(ctx, p)
	}
	switch p {
	case planLocal:
		if err := h.installLocally(ctx); err != nil {
			return err
		}
	case planReplaceLocal:
		// Disabled first: what enabled it names the unit that goes.
		if err := h.systemctl(ctx, "disable", "--quiet", serviceUnit); err != nil {
			return err
		}
		if err := h.removeLocal(); err != nil {
			return err
		}
		fmt.Println("Replaced the installation by the installer with the package's.")
	}
	// A reload runs the program that is running again, so the package's
	// program takes over only by a restart. Containers keep running.
	start := "reload-or-restart" // starts it if it is not running
	if p == planReplaceLocal {
		start = "restart"
	}
	for _, args := range [][]string{
		{"daemon-reload"},
		{"enable", "--quiet", serviceUnit},
		{start, serviceUnit},
	} {
		if err := h.systemctl(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}

// Install sets this machine up and starts the agent. With a service and keys
// it writes them to agent.InstallConf, and the keys to agent.KeysDir; a later
// file in agent.ConfigDir that names others wins over them. Without, the
// settings must be there already.
func Install(ctx context.Context, service string, keys []string) error {
	switch {
	case onMac && !exists("/bin/launchctl"):
		return errors.New("this machine has no launchd")
	case !onMac && !exists("/run/systemd/system"):
		return errors.New("this machine does not run systemd")
	}
	p, err := machine.plan(ctx)
	if err != nil {
		return err
	}
	path := agent.DefaultConfigPath
	// A file that would be refused stops this before anything is written.
	if err := agent.CheckFile(path); err != nil {
		return err
	}
	if service != "" {
		// settings.json, and the copy in path, are for an earlier version
		// if an update is taken back.
		if err := agent.SaveInstalled(path, service, keys); err != nil {
			return err
		}
		if err := agent.WriteInstallConf(service, keys); err != nil {
			return err
		}
	} else if _, err := agent.ConvertInstalled(); err != nil {
		return err
	}
	now, err := agent.LoadConfig(agent.ConfigFile)
	if err != nil {
		return err
	}
	from := now.Origins()
	if service != "" && !strings.HasPrefix(from["FLEETD_URL"], agent.InstallConf+":") && now.Service != strings.TrimRight(service, "/") {
		fmt.Printf("%s names another service, which it keeps: %s\n", from["FLEETD_URL"], now.Service)
	}
	if service != "" && !strings.HasPrefix(from["FLEET_RELEASE_KEYS"], agent.InstallConf+":") {
		fmt.Printf("%s names release keys of its own, which it keeps.\n", from["FLEET_RELEASE_KEYS"])
	}
	return machine.apply(ctx, p)
}

// Stop stops the agent for good, and with it every container.
func Stop(ctx context.Context) error {
	if onMac {
		return machine.stopDaemon(ctx)
	}
	if !exists("/run/systemd/system") || systemctl(ctx, "cat", serviceUnit) != nil {
		return nil
	}
	return systemctl(ctx, "disable", "--now", "--quiet", serviceUnit)
}

// RemoveFiles deletes what Install and the agent have written. What belongs to
// a package stays.
func RemoveFiles(ctx context.Context, cfg *agent.Config) error {
	var errs []error
	packaged := Packaged(ctx)
	switch {
	case onMac && packaged:
		errs = append(errs, os.RemoveAll(localReceipt)) // the rest is the package's
	case !packaged || machine.local():
		errs = append(errs, machine.removeLocal())
		if !onMac && exists("/run/systemd/system") {
			errs = append(errs, systemctl(ctx, "daemon-reload"))
		}
	}
	if onMac {
		errs = append(errs, os.RemoveAll(DaemonLog))
	}
	for _, d := range []string{cfg.StateDir(), cfg.RunDir()} {
		errs = append(errs, os.RemoveAll(d))
	}
	etc := filepath.Dir(agent.DefaultConfigPath)
	if onMac && packaged {
		errs = append(errs, removeAllBut(etc, macPackageConf))
	} else {
		errs = append(errs, os.RemoveAll(etc))
	}
	return errors.Join(errs...)
}

// removeAllBut deletes dir and what it holds, apart from keep, a file below
// it, and the directories that lead to keep. Without keep, it deletes all.
func removeAllBut(dir, keep string) error {
	if info, err := os.Lstat(keep); err != nil || !info.Mode().IsRegular() || !strings.HasPrefix(keep, dir+"/") {
		return os.RemoveAll(dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		switch {
		case path == keep:
		case e.IsDir() && strings.HasPrefix(keep, path+"/"):
			errs = append(errs, removeAllBut(path, keep))
		default:
			errs = append(errs, os.RemoveAll(path))
		}
	}
	return errors.Join(errs...)
}

func systemctl(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput() //nolint:gosec // fixed arguments
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// restorecon gives files, and what is below them, the labels of the machine's
// SELinux policy, as a relabelling would. Without SELinux it does nothing.
func restorecon(ctx context.Context, paths ...string) error {
	if !selinux.Enabled() {
		return nil
	}
	out, err := exec.CommandContext(ctx, "restorecon", append([]string{"-R"}, paths...)...).CombinedOutput() //nolint:gosec // our own paths
	if err != nil {
		return fmt.Errorf("restorecon: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// SELinuxProblem says why the agent, which is the program self, cannot work
// if SELinux confines it to init_t, and how to fix it. It is empty otherwise.
// systemd leaves a program in init_t unless it is labelled bin_t or usr_t:
// lib_t, below /usr/local/lib, is not.
func SELinuxProblem(self, service string) string {
	if !selinux.Enforcing() || selinux.Domain() != "init_t" {
		return ""
	}
	return selinuxProblem(self, selinux.FileType(self), service)
}

func selinuxProblem(self, label, service string) string {
	relabel := "sudo restorecon -v " + self
	if self == localBinary {
		relabel = "sudo restorecon -Rv " + localDir
	}
	fix := relabel + " && sudo systemctl restart " + serviceUnit
	switch {
	case label == "bin_t" || label == "usr_t":
		fix = "sudo systemctl restart " + serviceUnit
	case inLegacy(self) && service != "":
		fix = "run the installer again: curl -fsSL " + strings.TrimRight(service, "/") + "/install.sh | sh"
	case inLegacy(self):
		fix = "run the installer again"
	}
	return fmt.Sprintf("SELinux is enforcing and htc-zygote runs as init_t, which cannot reach Docker or the service, as %s is labelled %s. To fix it, %s",
		self, cmp.Or(label, "nothing"), fix)
}
