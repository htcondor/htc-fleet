# sif2oci

`sif2oci` converts a `.sif` image, as Apptainer and SingularityCE build them,
to an archive that `docker load` reads. It reads the image's SquashFS file
system directly: it needs no root, no mount, no FUSE and no Apptainer.

```sh
sif2oci -t me/img:1 img.sif | docker load
docker run --rm me/img:1 python3 --version
```

`sif2oci load` loads the image only if Docker does not have it yet, under a
name made of the file's SHA-256, and `sif2oci-prepare-job` is an HTCondor
hook that runs `.sif` jobs as Docker jobs of those images; see
[HTCondor](#htcondor).

## Build

`sif2oci/` is a Go module of its own, `github.com/htcondor/htc-fleet/sif2oci`.
From this directory, with the Go version that `go.mod` names:

```sh
go build ./cmd/sif2oci ./cmd/sif2oci-prepare-job
go test ./...
```

Its packages import only the standard library, each other and the
compression libraries. htc-fleet's `go.mod` replaces the module with this
directory.

## Usage

```
sif2oci [-t TAG]... [-o FILE] [--punch] IMAGE.sif
sif2oci --inspect IMAGE.sif
sif2oci load [-t TAG]... [--prefix PREFIX] [--expect NAME] [--same-owner] IMAGE.sif
```

- `-t TAG`, `--tag TAG`: a name for the image, such as `me/img:1`. It may be
  given more than once. Without one, `docker load` loads the image by its ID.
- `-o FILE`: write the archive to `FILE` instead of standard output. It is
  written to a new file in `FILE`'s directory, which replaces `FILE` once the
  archive is whole; a failed conversion leaves `FILE` as it was. A `FILE`
  that is there and is not a regular file, such as a FIFO or `/dev/stdout`,
  is written to directly. `FILE` may not be the image.
- `--punch`: on Linux, free the blocks of the `.sif` file as they are
  converted, for a disk that cannot hold both. The file keeps its size but
  is left as zeros, so it is no longer an image. On a file system that
  cannot free a file's blocks, the file is kept whole and a message says so.
- `--inspect`: convert nothing; print where the file system is, its
  architecture, compression, block size, inode count and data size, and the
  memory and disk converting it takes.

It exits 0 on success, 1 on a failure, with a message on standard error,
and 2 on a usage error. `IMAGE.sif` may also be a bare SquashFS file. A
file named `load` is given as `./load`.

### sif2oci load

```sh
docker run --rm "$(sif2oci load img.sif)" python3 --version
```

`sif2oci load` names the image `PREFIX:sha256-HEX`, where `HEX` is the
SHA-256 of the file, and asks `docker image inspect` whether Docker has
that image. If it does, the image only gets the `-t` names, with
`docker tag`. If not, the file is converted into `docker load`, after the
memory and disk checks below; the disk checked is the one of Docker's
`DockerRootDir`, as `docker info` gives it. It prints the name.

- `--prefix PREFIX`: the repository that the image is named in;
  `sif2oci.invalid/sif` by default. It is a Docker repository in lower case,
  of at most 128 characters, whose first part is a registry host, with a
  `.` or a port, or `localhost`. A `.invalid` host is never a real
  registry.
- `-t TAG`, `--tag TAG`: another name for the image.
- `--expect NAME`: load the file only if its name is `NAME`. If Docker has
  `NAME`, the file is not read.
- `--docker COMMAND`: the docker command; `$DOCKER`, or `docker` in `PATH`.
- `--lock-dir DIR`: where the lock files are; the system's temporary
  directory by default; a command run as root should be given a directory
  that only root writes in. On Linux and macOS, loads of the same image wait for
  each other on a lock file there, made readable by every user, and only
  the first converts it. Elsewhere, both convert it and give Docker the same
  image. A lock file that cannot be had is said on standard error and the
  load goes on without it.
- `--same-owner`: load the file only if it belongs to the owner of its
  directory (Linux and macOS). The file itself may never be a symbolic link.
- `--data-root DIR`: the directory whose file system Docker keeps its images
  on, if `docker info` does not say.

## What is converted

The image becomes one layer with every file, directory, symbolic link, hard
link and FIFO of the file system, in the order of their data. The same image
always gives the same archive.

- **Compression:** gzip, zstd, xz and lz4. lzo and lzma are refused.
- **Partitions:** only SquashFS: the primary one, or the system one if there
  is no primary. Images whose root is ext3 or another file system are
  refused.
- **Encrypted** images are refused.
- **Left out:** device nodes, sockets and whiteout files (`.wh.*`). Setuid
  and setgid bits are cleared, as Apptainer mounts the image `nosuid`.
- **Not carried:** extended attributes, including file capabilities and
  SELinux labels; the SIF's signatures and definition file.
- **Configuration:** the architecture is the SIF header's, or the
  converting machine's if the header gives none; the creation time is the
  header's; `PATH` is set to the usual directories. There are no labels.

### Apptainer's environment and the passwd entry

An image with Apptainer's `/.singularity.d/actions/exec` and a shell
(`/bin/sh` or `/usr/bin/sh`) gets that action as its entrypoint. It sources
the image's `/.singularity.d/env/*.sh`, the `%environment` of its definition
file, and then runs the container's command, so `docker run IMAGE CMD` runs
`CMD` as `apptainer exec IMAGE CMD` does. A command is needed: the image's
`%runscript` is not the default, but `docker run IMAGE
/.singularity.d/runscript` runs it.

Docker runs a container as a user ID that the image may not name, where
Apptainer would add an entry for it. So the entrypoint starts with a short
POSIX shell script, `/.singularity.d/sif2oci/start`, that adds the
container's user and group to `/etc/passwd` and `/etc/group` if they are
not there, and then runs the action. The entry is named after the `Owner` in
the HTCondor job ad that `$_CONDOR_JOB_AD` names, if there is one, or `job`;
its home is `$HOME`, or `/`. The layer makes both files writable by any
user, and adds empty ones where the image has none.

Not done as Apptainer does: the container does not get `APPTAINER_CONTAINER`
or `APPTAINER_NAME`, and nothing is bound into it, the home directory
included. Pass those with `docker run -e` and `-v` as needed.

An image without the action and a shell gets no entrypoint, and nothing is
added to it.

## Memory and disk

The conversion keeps the file system's directory tree in memory: about
256 MiB, and 1 KiB for each inode (file, directory or link). An image may
have at most 4M inodes, so a conversion takes at most some 4.25 GiB. The
data itself is streamed. `--inspect` gives the figure for an image.

A file system may have at most 8 MiB in one directory listing, 256 MiB of
paths in all, paths of 4096 bytes and directories 512 deep. It may list no
more inodes than its superblock gives, and no inode under more names than
it has links; its files may list no more blocks in all than one for every
64 bytes of the file system, or a million; and no two directories may share
any part of a listing.

The archive is the size of the image's files, decompressed: at least the
data size that `--inspect` gives, which is compressed, and often a few times
more. With `-o`, the conversion checks that `FILE`'s file system has room for
the archive before writing. `docker load` then needs twice the archive free,
and a GiB, while it unpacks the layer.

## HTCondor

`sif2oci-prepare-job` is a prepare-job hook for HTCondor execution points
that have Docker. The starter runs it after the job's input is transferred,
as the job's user, with the job's ad on standard input, and merges what it
prints into the ad.

```
sif2oci-prepare-job [--prefix PREFIX] [--load [--docker COMMAND]] [--lock-dir DIR] [--data-root DIR]
```

A vanilla or container universe job whose `DockerImage`, or else
`ContainerImage`, names a file ending in `.sif` that is in the job's
directory, `$_CONDOR_JOB_IWD`, becomes a Docker job:

```
DockerImage = "sif2oci.invalid/sif:sha256-HEX"
WantDocker = true
WantDockerImage = true
WantContainer = false
WantSIF = false
WantSandboxImage = false
DockerPullPolicy = ""
```

The file is the last part of the image's path or URL, as HTCondor
transfers it. The hook reads the file's SIF header and SquashFS superblock
and its SHA-256; it does not convert it. Other jobs are left as they are,
and nothing is printed.

The job is held, with `HookStatusCode = 1` and a `HookStatusMessage`, when
the `.sif` file is not in the job's directory, is not a regular file,
cannot be read, or is not an image that sif2oci converts, and when the job
itself names an image under the prefix. With `--load`, a failure of
Docker's or a disk too full sends it back to the queue, with
`HookStatusCode = 300`. The hook exits 1 on any other failure, which holds
the job, and 2 on a usage error.

Docker gets the image from `sif2oci load`, in one of two ways.

### With a docker wrapper

The hook only names the image. HTCondor's `DOCKER` is a wrapper, such as
[`examples/docker-wrapper.sh`](examples/docker-wrapper.sh) installed as
`/usr/local/libexec/sif2oci-docker`, that runs every command with the real
docker, except that:

- `docker pull` of an image under the prefix does nothing. HTCondor pulls a
  job's image before it creates the container, the first time a user runs
  it.
- `docker create` or `docker run` of an image under the prefix first runs
  `sif2oci load --expect IMAGE` on the `.sif` files in the container's
  `--workdir`, the job's directory, until one is the image. Docker may have
  it already, and then nothing is read. It passes `--same-owner`, so only a
  file that belongs to the owner of the job's directory is read, and takes
  its locks in `/run/sif2oci`, a directory only root writes in.

The wrapper reads the job's directory, which only the job's user can read
with HTCondor's default `JOB_EXECDIR_PERMISSIONS = user`. HTCondor runs
docker as its own user, so the wrapper runs as root through `sudo`; HTCondor
reads a `DOCKER` that starts with `sudo ` as that. The paths of docker and
sif2oci, and the prefix, are set at the top of the wrapper: HTCondor runs
docker with an environment of its own.

```
# /etc/condor/config.d/50-sif2oci.conf
STARTER_JOB_HOOK_KEYWORD = SIF2OCI
SIF2OCI_HOOK_PREPARE_JOB = /usr/local/bin/sif2oci-prepare-job
SIF2OCI_HOOK_PREPARE_JOB_ARGS = --prefix sif2oci.invalid/sif

DOCKER = sudo /usr/local/libexec/sif2oci-docker

# .sif jobs match only machines that advertise HasSIF.
HasSIF = True
STARTD_ATTRS = $(STARTD_ATTRS) HasSIF
```

```
# /etc/sudoers.d/sif2oci
condor ALL=(root) NOPASSWD: /usr/local/libexec/sif2oci-docker
```

### With --load

```
SIF2OCI_HOOK_PREPARE_JOB_ARGS = --load --docker /usr/bin/docker
DOCKER_TRUST_LOCAL_IMAGES = True
```

The hook runs `sif2oci load` itself, as the job's user, who must be able to
run docker against the Docker daemon that HTCondor uses. Without a wrapper,
HTCondor's `docker pull` of the image fails, as its registry host does not
exist: `DOCKER_TRUST_LOCAL_IMAGES = True` has HTCondor run images that
Docker has without pulling them, for every job. A wrapper that passes
`docker pull` of the prefix, as the example does, works as well.

### Notes

- `STARTER_JOB_HOOK_KEYWORD` runs the hook for every job.
  `STARTER_DEFAULT_JOB_HOOK_KEYWORD` runs it only for jobs that do not name
  hooks of their own, with `HookKeyword`.
- `<KEYWORD>_HOOK_PREPARE_JOB_ARGS` is in HTCondor 23.2 and later. On an
  earlier version, `<KEYWORD>_HOOK_PREPARE_JOB` names a script that runs
  `sif2oci-prepare-job` with its flags.
- The hook sends every `.sif` job to Docker, on a machine with Apptainer as
  well.
- The container runs the job's command through Apptainer's `exec` action,
  as described above, as the job's user, with the job's directory mounted.
- HTCondor's `DOCKER_IMAGE_CACHE_SIZE` removes converted images as it does
  others; the next job with the image loads it again.

## Go package

```sh
go get github.com/htcondor/htc-fleet/sif2oci@v1.2.3
```

The module's versions are htc-fleet's: each release `v1.2.3` of htc-fleet
tags this directory `sif2oci/v1.2.3` at the same commit.

The command is a thin layer over the `sif2oci` package:

- `sif2oci.Write` writes the archive of an image read through an
  `io.ReaderAt`; `Options` set the workers, the architecture to assume, a
  disk check (`Room`) and the freeing of blocks (`Punch`).
- `sif2oci.Inspect` reads the superblock; `Memory` and `Need` give the
  memory and disk a conversion takes; `Free` asks how much is free.
- `sif2oci.Unchanged` checks that a file did not change while it was read.
- `sif2oci/name` names an image by the SHA-256 of its `.sif` file under a
  prefix, and checks prefixes.
- `sif2oci/sif` finds the SquashFS partition of a SIF file.
- `sif2oci/squashfs` reads a SquashFS 4.0 file system.

## Not yet

- Writing an OCI image layout instead of a `docker load` archive.
- Pushing the image to a registry.
- Extended attributes.
