# sif2oci

`sif2oci` converts a `.sif` image, as Apptainer and SingularityCE build them,
to an archive that `docker load` reads. It reads the image's SquashFS file
system directly: it needs no root, no mount, no FUSE and no Apptainer.

```sh
sif2oci -t me/img:1 img.sif | docker load
docker run --rm me/img:1 python3 --version
```

## Build

`sif2oci/` is a Go module of its own, `github.com/htcondor/htc-fleet/sif2oci`.
From this directory, with the Go version that `go.mod` names:

```sh
go build ./cmd/sif2oci
go test ./...
```

Its packages import only the standard library, each other and the
compression libraries. htc-fleet's `go.mod` replaces the module with this
directory.

## Usage

```
sif2oci [-t TAG]... [-o FILE] [--punch] IMAGE.sif
sif2oci --inspect IMAGE.sif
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
and 2 on a usage error. `IMAGE.sif` may also be a bare SquashFS file.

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
- `sif2oci/sif` finds the SquashFS partition of a SIF file.
- `sif2oci/squashfs` reads a SquashFS 4.0 file system.

## Not yet

- Writing an OCI image layout instead of a `docker load` archive.
- Pushing the image to a registry.
- Extended attributes.
