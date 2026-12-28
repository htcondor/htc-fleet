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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/pelicanplugin"
	"github.com/htcondor/htc-fleet/linux/sifimage"
)

// A .sif image becomes a Docker image with one layer, which "docker load"
// reads as this program writes it, without an archive on disk.
//
// A file in the job's directory, which this program cannot read, is read by
// a container of the release's own image, as the job's user, with no network,
// that checks the file's SHA-256 against the image's name and writes the
// archive. An object of the OSDF is downloaded here, through the Pelican
// cache, or without it as HTCondor's plugin does, and converted here, giving
// up each block of the download once it has been read.

// punchDownloads is whether a download is given up as it is converted.
var punchDownloads = true

// labelSHA256 is the label of a converted image that gives the SHA-256 of
// the .sif image it was made from.
const labelSHA256 = "edu.wisc.chtc.htc-ep.sif-sha256"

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
	unlock, err := lock(name)
	if err != nil {
		return failure(err.Error())
	}
	defer unlock()
	if found, err := present(ctx, name); err != nil || found {
		return err
	}
	began := time.Now()
	if n.Path != "" {
		err = w.convertObject(ctx, n, name)
	} else {
		err = w.convertFile(ctx, n, name, j)
	}
	if err != nil {
		htcep.Log("ContainerLog", fmt.Sprintf("image %s could not be made: %v", j.image, err))
		return err
	}
	htcep.Log("ContainerLog", fmt.Sprintf("image %s made from a .sif image in %.0f s", j.image, time.Since(began).Seconds()))
	return nil
}

// lock keeps two jobs from converting the same image at once.
func lock(name string) (func(), error) {
	sum := sha256.Sum256([]byte(name))
	f, err := os.OpenFile(filepath.Join(htcep.Execute, ".sif-"+hex.EncodeToString(sum[:8])+".lock"), os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // a fixed directory
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil { //nolint:gosec // a file descriptor
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

// load runs "docker load" on what write writes.
func load(ctx context.Context, write func(io.Writer) error) error {
	r, wr, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, docker, "load", "--quiet") //nolint:gosec // a fixed command
	cmd.Stdin, cmd.Stderr = r, os.Stderr
	if err := cmd.Start(); err != nil {
		_, _ = r.Close(), wr.Close()
		return err
	}
	_ = r.Close()
	werr := write(wr)
	_ = wr.Close()
	lerr := cmd.Wait()
	if werr != nil {
		return werr
	}
	if lerr != nil {
		return failure("docker load: " + lerr.Error())
	}
	return nil
}

// convertFile converts a file in the job's directory, in a container of
// the release's image, as the job's user.
func (w wrapper) convertFile(ctx context.Context, n sifimage.Name, name string, j job) error {
	args := append([]string{"run", "--rm", "--attach=stdout", "--attach=stderr"}, w.confinementWithoutGPU()...)
	args = append(args, fmt.Sprintf("--name=HTCJobSIF_PID%d", os.Getpid()), "--network=none", "--memory=4g", "--memory-swap=4g",
		"--volume="+j.sandbox+":"+j.sandbox, "--workdir="+j.workdir, "--user="+j.uid+":"+j.gid,
		w.setting["IMAGE"], htcep.Lib+"/sif-image", "--sha256", n.SHA256, "--tag", name, "--", n.File)
	return load(ctx, func(out io.Writer) error {
		cmd := exec.CommandContext(ctx, docker, args...) //nolint:gosec // checked names and numbers
		cmd.Stdout, cmd.Stderr = out, os.Stderr
		if err := cmd.Run(); err != nil {
			if _, failed := status(err); failed {
				return refusal("the .sif image could not be converted")
			}
			return err
		}
		return nil
	})
}

// confinementWithoutGPU are a job's options without the GPU.
func (w wrapper) confinementWithoutGPU() []string {
	all := w.confinement(false)
	gpu := w.gpuArgs(false)
	return all[:len(all)-len(gpu)]
}

// convertObject downloads an object and converts it here.
func (w wrapper) convertObject(ctx context.Context, n sifimage.Name, name string) error {
	if o, ok := sifimage.Lookup(ctx, w.cacheSocket, n.Path); ok {
		var st unix.Statfs_t
		if unix.Statfs(htcep.Execute, &st) == nil && free(st) < 3*o.Size {
			return refusal("there is not enough disk space for the .sif image")
		}
	}
	folder, err := os.MkdirTemp(htcep.Execute, ".image-")
	if err != nil {
		return failure(err.Error())
	}
	defer func() { _ = os.RemoveAll(folder) }()
	path := filepath.Join(folder, "image.sif")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a new file in a new directory
	if err != nil {
		return failure(err.Error())
	}
	defer func() { _ = f.Close() }() // the one open at the end
	sums, err := sifimage.Fetch(ctx, w.cacheSocket, n.Path, f)
	if err != nil && ctx.Err() == nil {
		// As HTCondor's plugin does without the cache
		_ = f.Close()
		_ = os.Remove(path)
		if err = fetchWithPlugin(ctx, "pelican://"+htcep.Federation()+n.Path, folder, path); err == nil {
			if f, err = os.OpenFile(path, os.O_RDWR, 0); err == nil { //nolint:gosec // what the plugin wrote
				sums, err = sifimage.Hash(f)
			}
		}
	}
	if err != nil {
		return failure("the .sif image could not be downloaded: " + err.Error())
	}
	if !sums.Matches(n.Checksum) {
		return refusal("the .sif image changed while it was downloaded")
	}
	shared := ours + sifimage.LocalName(sums.SHA256)
	if found, err := present(ctx, shared); err != nil {
		return err
	} else if found {
		return exec.CommandContext(ctx, docker, "tag", shared, name).Run() //nolint:gosec // checked names
	}
	opts := sifimage.Options{Room: sifimage.Room(htcep.Execute)}
	if punchDownloads {
		opts.Punch = sifimage.Punch(f)
	}
	err = load(ctx, func(out io.Writer) error {
		_, err := sifimage.Write(out, f, sums.Size, sifimage.Image{Tags: []string{name, shared}, Labels: map[string]string{labelSHA256: sums.SHA256}}, opts)
		return err
	})
	if errors.Is(err, sifimage.ErrNoRoom) {
		return refusal(err.Error())
	}
	return err
}

// fetchWithPlugin downloads a URL to a file with HTCondor's plugin.
func fetchWithPlugin(ctx context.Context, url, folder, path string) error {
	in, out := filepath.Join(folder, "in"), filepath.Join(folder, "out")
	ad := fmt.Sprintf("[ Url = %q; LocalFileName = %q ]\n", url, path)
	if err := os.WriteFile(in, []byte(ad), 0o600); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, pelicanplugin.Plugin, "-infile", in, "-outfile", out) //nolint:gosec // a checked URL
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

// free is the space that a file system has for those who are not root.
func free(st unix.Statfs_t) int64 {
	return int64(st.Bavail) * int64(st.Bsize) //nolint:gosec,unconvert // sizes of a file system; Bsize is int64 on Linux only
}
