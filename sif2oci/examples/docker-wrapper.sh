#!/bin/sh
# Copyright 2026 Morgridge Institute for Research
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# An example of HTCondor's DOCKER for machines whose .sif jobs
# sif2oci-prepare-job makes Docker jobs of; see README.md. It runs every
# command with the real docker. "docker pull" of a .sif job's image does
# nothing, and "docker create" or "docker run" of one first loads it, with
# "sif2oci load", from the .sif file in the job's directory, the one whose
# SHA-256 the image is named after.
#
# HTCondor runs docker with an environment of its own: set these here.
: "${SIF2OCI_DOCKER:=/usr/bin/docker}"
: "${SIF2OCI:=/usr/local/bin/sif2oci}"
: "${SIF2OCI_PREFIX:=sif2oci.invalid/sif}"
# The lock files, in a directory that only this script's user writes in.
: "${SIF2OCI_LOCK_DIR:=/run/sif2oci}"

# ours is whether an argument names the image of a .sif file.
ours() {
	case $1 in "$SIF2OCI_PREFIX":sha256-*) return 0 ;; esac
	return 1
}

case ${1-} in
pull)
	last=''
	for last; do :; done
	if ours "$last"; then exit 0; fi
	;;
create | run)
	image='' workdir='' previous=''
	for arg; do
		case $previous in --workdir | -w) workdir=$arg ;; esac
		case $arg in --workdir=*) workdir=${arg#--workdir=} ;; esac
		if [ -z "$image" ] && ours "$arg"; then image=$arg; fi
		previous=$arg
	done
	if [ -n "$image" ]; then
		if [ -z "$workdir" ]; then
			echo "docker $1 of $image names no --workdir" >&2
			exit 1
		fi
		mkdir -m 0700 "$SIF2OCI_LOCK_DIR" 2>/dev/null || [ -d "$SIF2OCI_LOCK_DIR" ] || exit 1
		loaded=''
		for file in "$workdir"/*.sif; do
			if [ -f "$file" ] && [ ! -L "$file" ] &&
				"$SIF2OCI" load --docker "$SIF2OCI_DOCKER" --prefix "$SIF2OCI_PREFIX" \
					--lock-dir "$SIF2OCI_LOCK_DIR" --same-owner --expect "$image" "$file" >/dev/null; then
				loaded=yes
				break
			fi
		done
		if [ -z "$loaded" ]; then
			echo "no .sif file in $workdir is the image $image" >&2
			exit 1
		fi
	fi
	;;
esac
exec "$SIF2OCI_DOCKER" "$@"
