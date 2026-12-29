// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package dockerwrap

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/pelicanplugin"
	"github.com/htcondor/htc-fleet/linux/sifimage"
	"github.com/htcondor/htc-fleet/sif2oci"
)

// A .sif image becomes a Docker image with one layer, which "docker load"
// reads as sif-image writes it, without an archive on disk.
//
// The image has the name that the job gives it, as any job's image does,
// and a shared name, of the SHA-256 of the .sif image, that a job with the
// same image under another name is given the image by. The shared name goes
// once no other name is left; see dropShared.
//
// sif-image runs in a container of the release's own image, as the job's
// user, with no network, within the job's CPUs, and with memory for the
// number of inodes the image's superblock gives. It checks the file's
// SHA-256 against the image's name and writes the archive. A file in the
// job's directory is converted where it is. An object of the OSDF is first
// downloaded, through the Pelican cache, or without it as HTCondor's plugin
// does, into a directory of its own in downloadDir, which counts against no
// job's disk; the container has only that directory, and the file's blocks
// are given up as they are read. HTCondor runs this program as its own
// user, which cannot write in the job's directory, nor read it.
//
// A bad image is refused, which holds the job. Running out of memory,
// Docker's failures and running out of time are failures; the job is held
// unless the startd evicts it over a fault of the machine first. A job that
// the disk is too full for waits to be evicted; see leaving.go. One that
// needs more free than the whole disk holds is refused.

// Settings that tests change
var (
	// punchDownloads is whether a download is given up as it is converted.
	punchDownloads = true
	// lockDir is where the locks of conversions are.
	lockDir = htcep.Execute
	// convertTime is the most time a conversion may take.
	convertTime = time.Hour
	// plugin is HTCondor's plugin.
	plugin = pelicanplugin.Plugin
	// fetch downloads an object through the cache.
	fetch = sifimage.Fetch
	// downloadDir is where objects are downloaded, each in a directory of
	// its own.
	downloadDir = filepath.Join(htcep.Execute, ".sif-downloads")
	// freeSpace is the space free on the file system of a directory, or -1
	// if that cannot be asked.
	freeSpace = func(dir string) int64 {
		if free, ok := sif2oci.Free(dir); ok {
			return free
		}
		return -1
	}
	// totalSpace is the size of the file system of a directory, or -1 if
	// that cannot be asked.
	totalSpace = func(dir string) int64 {
		if total, ok := sif2oci.Total(dir); ok {
			return total
		}
		return -1
	}
)

const (
	// conversionName starts the names of conversions' containers.
	conversionName = "HTCJobSIF_"
	// fewCPUs are a conversion's CPUs when the job's are not known.
	fewCPUs = 2
	// inspectMemory is the memory of the container that reads an image's
	// superblock, or the job's ad.
	inspectMemory = 256 << 20
	// readTime is the most time that reading the job's ad may take.
	readTime = time.Minute
	// downloaded is the name of a download in its directory.
	downloaded = "image.sif"
	// pluginPath is the PATH that HTCondor's plugin is given.
	pluginPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

// convert makes the image of a .sif job, unless Docker has it.
func (w wrapper) convert(ctx context.Context, j job) error {
	n, ok := sifimage.Parse(j.image)
	if !ok || n.SHA256 == "" && n.Path == "" {
		return refusef("%.200q is not the name of a converted image", j.image)
	}
	name, err := w.local(j.image)
	if err != nil {
		return err
	}
	locked := name
	if n.File != "" {
		locked = sharedName(n.SHA256)
	}
	unlock, err := lock(locked)
	if err != nil {
		return failure(err.Error())
	}
	defer unlock()
	if found, err := present(ctx, name); err != nil {
		return failure("docker: " + err.Error())
	} else if found {
		return nil
	}
	if n.File != "" {
		if named, err := nameShared(ctx, sharedName(n.SHA256), name); err != nil || named {
			return err
		}
	}
	began := time.Now()
	limited, cancel := context.WithTimeout(ctx, convertTime)
	defer cancel()
	if n.Path != "" {
		err = w.convertObject(limited, n, name, j)
	} else {
		err = w.convertFile(limited, n, name, j)
	}
	if err != nil && ctx.Err() == nil && errors.Is(limited.Err(), context.DeadlineExceeded) {
		err = failure(fmt.Sprintf("the conversion took more than %s", convertTime))
	}
	if err != nil {
		htcep.Log("ContainerLog", fmt.Sprintf("image %s could not be made: %v", j.image, err))
		return err
	}
	htcep.Log("ContainerLog", fmt.Sprintf("image %s made from a .sif image in %.0f s", j.image, time.Since(began).Seconds()))
	return nil
}

// sharedName is the name of the image of a .sif image of this SHA-256 that
// every job with that image shares.
func sharedName(sha256 string) string { return ours + sifimage.LocalName(sha256) }

// isShared is whether a name is one that sharedName gives.
func isShared(name string) bool { return strings.HasPrefix(name, ours+sifimage.Host+"/sif:") }

// nameShared gives the image of a shared name another name, if Docker has
// it, and says whether it did. dropShared, which takes no lock, may remove
// the shared name in between: then the image is converted again.
func nameShared(ctx context.Context, shared, name string) (bool, error) {
	found, err := present(ctx, shared)
	if err != nil {
		return false, failure("docker: " + err.Error())
	}
	if !found {
		return false, nil
	}
	if err := exec.CommandContext(ctx, docker, "tag", shared, name).Run(); err != nil { //nolint:gosec // checked names
		if still, perr := present(ctx, shared); perr == nil && !still {
			return false, nil
		}
		return false, failure("docker tag: " + err.Error())
	}
	return true, nil
}

// lock keeps two jobs from converting the same image at once.
func lock(name string) (func(), error) {
	sum := sha256.Sum256([]byte(name))
	f, err := os.OpenFile(filepath.Join(lockDir, ".sif-"+hex.EncodeToString(sum[:8])+".lock"), os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // a fixed directory
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil { //nolint:gosec // a file descriptor
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

// load runs "docker load" on what write writes. If write fails after
// "docker load" took the archive, the images it named are removed. A
// "docker load" that fails is a failure, whatever write returned, unless
// write found the disk too full.
func load(ctx context.Context, tags []string, write func(io.Writer) error) error {
	r, wr, err := os.Pipe()
	if err != nil {
		return failure(err.Error())
	}
	cmd := exec.CommandContext(ctx, docker, "load", "--quiet") //nolint:gosec // a fixed command
	cmd.Stdin, cmd.Stderr = r, os.Stderr
	if err := cmd.Start(); err != nil {
		_, _ = r.Close(), wr.Close()
		return failure("docker load: " + err.Error())
	}
	_ = r.Close()
	werr := write(wr)
	_ = wr.Close()
	lerr := cmd.Wait()
	if full, ok := errors.AsType[tooFull](werr); ok {
		if lerr == nil {
			removeTags(tags)
		}
		return full
	}
	if lerr != nil {
		// What the conversion said may only be that "docker load" stopped
		// reading.
		why := "docker load: " + lerr.Error()
		if werr != nil {
			why += "; " + werr.Error()
		}
		return failure(why)
	}
	if werr != nil {
		removeTags(tags)
		return werr
	}
	return nil
}

// removeTags removes images, as far as it can.
func removeTags(tags []string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = exec.CommandContext(ctx, docker, append([]string{"rmi"}, tags...)...).Run() //nolint:gosec // names made here
}

// conversion is a run of sif-image in a container.
type conversion struct {
	memory int64    // bytes
	args   []string // sif-image's
	out    io.Writer
	// dir, if not "", is the only directory that the container has, and
	// where sif-image runs; otherwise the container has the job's sandbox,
	// and sif-image runs in the job's directory.
	dir      string
	readOnly bool // whether dir is mounted read-only
	quiet    bool // whether what sif-image says is kept from standard error
}

// convertFile converts a file in the job's directory.
func (w wrapper) convertFile(ctx context.Context, n sifimage.Name, name string, j job) error {
	memory, size, err := w.memoryFor(ctx, j, n.File)
	if err != nil {
		return err
	}
	shared := sharedName(n.SHA256)
	err = load(ctx, []string{name, shared}, func(out io.Writer) error {
		return w.runConversion(ctx, j, conversion{memory: memory, out: out,
			args: []string{"--sha256", n.SHA256, "--tag", name, "--tag", shared, "--", n.File}})
	})
	if full, ok := errors.AsType[tooFull](err); ok {
		return full.withImage(size)
	}
	return err
}

// memoryFor is the memory to convert a file in the job's directory in, from
// its superblock, which sif-image reads in a small container, and the
// file's size.
func (w wrapper) memoryFor(ctx context.Context, j job, file string) (int64, int64, error) {
	var out bytes.Buffer
	if err := w.runConversion(ctx, j, conversion{memory: inspectMemory, out: &limited{w: &out, left: 64 << 10},
		args: []string{"--inspect", "--", file}}); err != nil {
		return 0, 0, err
	}
	var info sifimage.Inspected
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		return 0, 0, failure("sif-image --inspect: " + err.Error())
	}
	memory, err := memoryOf(info.Info, j.memory)
	return memory, info.File, err
}

// memoryOf is the memory to convert an image in. The converter's own part,
// sif2oci.Memory(0), is the machine's, as the starter's memory is; the part
// for the image's files and directories may be no more than the job's
// memory, limit, if it is not 0.
func memoryOf(info sif2oci.Info, limit int64) (int64, error) {
	memory, err := sif2oci.Memory(info.Inodes)
	if err != nil {
		return 0, refusal(err.Error())
	}
	base, _ := sif2oci.Memory(0)
	if limit > 0 && memory-base > limit {
		need := (memory - base + 1<<20 - 1) >> 20
		return 0, refusef("converting the .sif image takes %d MiB of the job's memory, for its %d files and directories, and the job has %d MiB: "+
			"request_memory must be at least %d MiB", need, info.Inodes, limit>>20, need)
	}
	return memory, nil
}

// limited writes at most left bytes to w, and drops the rest.
type limited struct {
	w    io.Writer
	left int
}

func (l *limited) Write(b []byte) (int, error) {
	n := len(b)
	if len(b) > l.left {
		b = b[:l.left]
	}
	l.left -= len(b)
	if _, err := l.w.Write(b); err != nil {
		return 0, err
	}
	return n, nil
}

// runConversion runs sif-image in a container of the release's image, as
// the job's user, with no network, within the job's CPUs, and removes the
// container whether or not it ends.
func (w wrapper) runConversion(ctx context.Context, j job, c conversion) error {
	name := conversionName + random()
	cpus, procs := conversionCPUs(j)
	volume, workdir := j.sandbox+":"+j.sandbox, j.workdir
	if c.dir != "" {
		volume, workdir = c.dir+":"+c.dir, c.dir
		if c.readOnly {
			volume += ":ro"
		}
	}
	args := append([]string{"run", "--name=" + name, "--attach=stdout", "--attach=stderr"}, w.confinementWithoutGPU()...)
	args = append(args, "--network=none", fmt.Sprintf("--memory=%d", c.memory), fmt.Sprintf("--memory-swap=%d", c.memory), cpus,
		fmt.Sprintf("--env=GOMEMLIMIT=%d", c.memory/10*9), fmt.Sprintf("--env=GOMAXPROCS=%d", procs),
		"--volume="+volume, "--workdir="+workdir, "--user="+j.uid+":"+j.gid,
		w.setting["IMAGE"], htcep.Lib+"/sif-image")
	args = append(args, c.args...)
	defer removeContainer(name)
	var said bytes.Buffer
	cmd := exec.CommandContext(ctx, docker, args...) //nolint:gosec // checked names and numbers
	cmd.Stdout, cmd.Stderr = c.out, io.MultiWriter(os.Stderr, &limited{w: &said, left: 4096})
	if c.quiet {
		cmd.Stderr = &limited{w: &said, left: 4096}
	}
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	if err == nil || ctx.Err() != nil {
		return err
	}
	code, ran := status(err)
	switch {
	case !ran:
		return failure("docker: " + err.Error())
	case code == 137 || code == -9 || oomKilled(name):
		return failure("the conversion ran out of memory")
	case code == sifimage.ExitNoRoom:
		return tooFull{need: needed(said.String()), why: "the disk is too full to convert the .sif image"}
	case code == sifimage.ExitNoOutput || code == 128+int(syscall.SIGPIPE) || code == -int(syscall.SIGPIPE):
		return failure("the conversion's archive was not all read: " + lastLine(said.String()))
	case code == 1:
		return refusal("the .sif image could not be converted: " + lastLine(said.String()))
	}
	return failure(fmt.Sprintf("the conversion ended with status %d: %s", code, lastLine(said.String())))
}

// lastLine is the last line of a text, without sif-image's name.
func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return truncate(strings.TrimPrefix(lines[len(lines)-1], "sif-image: "), 300)
}

// conversionCPUs is the option that gives a conversion the job's CPUs, and
// how many those are: its CPU set, or as many CPUs as its CPU shares,
// which HTCondor gives as 100 for each, or a few.
func conversionCPUs(j job) (string, int) {
	if j.cpuset != "" {
		if n := countCPUs(j.cpuset); n > 0 {
			return "--cpuset-cpus=" + j.cpuset, n
		}
	}
	if shares, err := strconv.Atoi(j.shares); err == nil && shares > 0 {
		n := max(1, shares/100)
		return fmt.Sprintf("--cpus=%d", n), n
	}
	return fmt.Sprintf("--cpus=%d", fewCPUs), fewCPUs
}

// countCPUs is how many CPUs a CPU set such as 0-3,8 names, or 0.
func countCPUs(set string) int {
	n := 0
	for part := range strings.SplitSeq(set, ",") {
		lo, hi, ranged := strings.Cut(part, "-")
		a, err1 := strconv.Atoi(lo)
		b, err2 := a, error(nil)
		if ranged {
			b, err2 = strconv.Atoi(hi)
		}
		if err1 != nil || err2 != nil || b < a || b-a > 4096 {
			return 0
		}
		n += b - a + 1
	}
	return n
}

// random is 16 random hexadecimal digits.
func random() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// oomKilled is whether Docker says that a container ran out of memory.
func oomKilled(name string) bool {
	out, err := output(context.Background(), 10*time.Second, docker, "container", "inspect", "-f", "{{.State.OOMKilled}}", name)
	return err == nil && strings.TrimSpace(out) == "true"
}

// removeContainer removes a container, running or not.
func removeContainer(name string) {
	_, _ = output(context.Background(), 30*time.Second, docker, "rm", "-f", name)
}

// confinementWithoutGPU are a job's options without the GPU.
func (w wrapper) confinementWithoutGPU() []string {
	all := w.confinement(false)
	gpu := w.gpuArgs(false)
	return all[:len(all)-len(gpu)]
}

// convertObject downloads an object into a directory of its own, and
// converts it there.
//
// The directory is the wrapper's, which HTCondor runs as its own user, and
// is not in the job's directory, which that user can neither write nor
// read: the download counts against no job's disk. The job's user converts
// it, in a container that has that directory alone: the file, which only
// the wrapper can reach outside, may be read and written by anyone.
func (w wrapper) convertObject(ctx context.Context, n sifimage.Name, name string, j job) error {
	if err := os.MkdirAll(downloadDir, 0o700); err != nil {
		return failure(err.Error())
	}
	removeStale(downloadDir, time.Now())
	var size int64 // as the cache gives it
	if o, ok := sifimage.Lookup(ctx, w.cacheSocket, n.Path); ok {
		size = o.Size
		if need, free := size+sif2oci.Need(layerPerByte*size), freeSpace(downloadDir); free >= 0 && free < need {
			return tooFull{need: need, why: fmt.Sprintf("the disk is too full to download and convert the .sif image: it needs %d MiB free", inMiB(need))}
		}
	}
	folder, err := os.MkdirTemp(downloadDir, "")
	if err != nil {
		return failure(err.Error())
	}
	defer func() { _ = os.RemoveAll(folder) }()
	dir, pluginDir := filepath.Join(folder, "image"), filepath.Join(folder, "plugin")
	if err := os.Mkdir(pluginDir, 0o700); err != nil {
		return failure(err.Error())
	}
	if err = os.Mkdir(dir, 0o700); err == nil {
		err = os.Chmod(dir, 0o755) //nolint:gosec // for the job's user, in the container
	}
	if err != nil {
		return failure(err.Error())
	}
	path := filepath.Join(dir, downloaded)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600) //nolint:gosec // a new file in a new directory
	if err != nil {
		return failure(err.Error())
	}
	defer func() { _ = f.Close() }() // the one open at the end
	sums, err := fetch(ctx, w.cacheSocket, n.Path, f)
	if err != nil && ctx.Err() == nil && !errors.Is(err, syscall.ENOSPC) {
		// As HTCondor's plugin does without the cache; a disk too full for
		// the download is as full for the plugin's.
		_ = f.Close()
		_ = os.Remove(path)
		if err = fetchWithPlugin(ctx, "pelican://"+htcep.Federation()+n.Path, pluginDir, path); err == nil {
			if f, err = os.OpenFile(path, os.O_RDWR|unix.O_NOFOLLOW, 0); err == nil { //nolint:gosec // what the plugin wrote
				sums, err = sifimage.Hash(f)
			}
		}
	}
	if errors.Is(err, syscall.ENOSPC) {
		return tooFull{}.withImage(size)
	}
	if err != nil {
		return failure("the .sif image could not be downloaded: " + err.Error())
	}
	if !sums.Matches(n.Checksum) {
		return failure("the .sif image changed while it was downloaded")
	}
	shared := sharedName(sums.SHA256)
	if named, err := nameShared(ctx, shared, name); err != nil || named {
		return err
	}
	info, err := sif2oci.Inspect(f, sums.Size)
	if err != nil {
		return refusal("the .sif image could not be converted: " + err.Error())
	}
	memory, err := memoryOf(info, j.memory)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o666); err != nil { //nolint:gosec // for the job's user, in the container
		return failure(err.Error())
	}
	args := []string{"--sha256", sums.SHA256, "--tag", name, "--tag", shared}
	if punchDownloads {
		args = append(args, "--punch")
	}
	tags := []string{name, shared}
	err = load(ctx, tags, func(out io.Writer) error {
		return w.runConversion(ctx, j, conversion{memory: memory, out: out, dir: dir, args: append(args, "--", downloaded)})
	})
	if full, ok := errors.AsType[tooFull](err); ok {
		return full.withImage(sums.Size)
	}
	return err
}

// removeStale removes what is left in dir of downloads whose conversions
// ended without removing them, as when the startd killed the job: what is
// older than a conversion may take.
func removeStale(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > convertTime+time.Minute {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

// fetchWithPlugin downloads a URL to a file with HTCondor's plugin, with
// an environment of its own.
func fetchWithPlugin(ctx context.Context, url, folder, path string) error {
	in, out := filepath.Join(folder, "in"), filepath.Join(folder, "out")
	ad := fmt.Sprintf("[ Url = %q; LocalFileName = %q ]\n", url, path)
	if err := os.WriteFile(in, []byte(ad), 0o600); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, plugin, "-infile", in, "-outfile", out) //nolint:gosec // a checked URL
	cmd.Env = pluginEnv(folder)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	result, _ := htcep.Read(out)
	if !strings.Contains(strings.ToLower(result), "transfersuccess = true") {
		return errors.New("HTCondor's plugin did not download it")
	}
	return nil
}

// pluginEnv is the environment of HTCondor's plugin: a PATH, and a home and
// temporary directory of its own.
func pluginEnv(folder string) []string {
	return []string{"PATH=" + pluginPath, "HOME=" + folder, "TMPDIR=" + folder}
}

// CheckConversion converts a .sif file in a job's directory as a job's
// would be, with the archive thrown away instead of loaded: self-test
// checks that conversions work on this machine.
func CheckConversion(ctx context.Context, sandbox, file string, uid, gid int) error {
	w := wrapper{setting: htcep.Settings(), read: htcep.Read, exists: exists}
	return w.checkConversion(ctx, job{sandbox: sandbox, workdir: sandbox, uid: strconv.Itoa(uid), gid: strconv.Itoa(gid)}, file)
}

func (w wrapper) checkConversion(ctx context.Context, j job, file string) error {
	f, err := os.Open(filepath.Join(j.workdir, file)) //nolint:gosec // self-test's own file
	if err != nil {
		return err
	}
	sums, err := sifimage.Hash(f)
	_ = f.Close()
	if err != nil {
		return err
	}
	memory, _, err := w.memoryFor(ctx, j, file)
	if err != nil {
		return err
	}
	return w.runConversion(ctx, j, conversion{memory: memory, out: io.Discard,
		args: []string{"--sha256", sums.SHA256, "--tag", sharedName(sums.SHA256), "--", file}})
}

// readJobAd is the job's ad, which the starter writes in the job's
// directory, where only the job's user can read it: sif-image reads it, as
// that user, in a small container that has the directory alone, read-only.
func (w wrapper) readJobAd(ctx context.Context, j job) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, readTime)
	defer cancel()
	var out bytes.Buffer
	if err := w.runConversion(ctx, j, conversion{memory: inspectMemory, out: &limited{w: &out, left: maxJobAd + 1},
		dir: j.workdir, readOnly: true, quiet: true, args: []string{"--read", "--", ".job.ad"}}); err != nil || out.Len() > maxJobAd {
		return "", false
	}
	return out.String(), true
}
