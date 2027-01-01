#!/usr/bin/env bash
# Write the indexes of the dnf and apt repositories of the htc-zygote
# packages in a directory, sign them with a gpg key, check the signatures,
# and put them in a tar file beside the packages:
#
#   repo-index.sh PKGDIR VERSION KEY [GPG-OPTION...]
#
# PKGDIR/htc-zygote-repository-VERSION.tar holds rpm/repodata/* (with
# repomd.xml.asc) and deb/Packages, Packages.gz, Release, Release.gpg and
# InRelease, as htc-fleetd serves them below /repo/. KEY names the signing
# key for gpg -u; the GPG-OPTIONs go to each gpg that signs. createrepo_c,
# apt-ftparchive, gpg and gpgv must be installed.
set -euo pipefail
pkgdir=$1 version=$2 key=$3
shift 3
out=$pkgdir/htc-zygote-repository-$version.tar
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/rpms" "$work/debs" "$work/out/rpm" "$work/out/deb"
rpms=("$pkgdir"/htc-zygote-*.rpm)
debs=("$pkgdir"/htc-zygote_*.deb)
[ -f "${rpms[0]}" ] || { echo "::error::no RPM in $pkgdir"; exit 1; }
[ -f "${debs[0]}" ] || { echo "::error::no deb in $pkgdir"; exit 1; }
cp "${rpms[@]}" "$work/rpms/"
cp "${debs[@]}" "$work/debs/"

sign() { gpg --batch --yes --digest-algo SHA512 -u "$key" "$@"; }

createrepo_c --quiet --no-database --general-compress-type=gz "$work/rpms"
cp -R "$work/rpms/repodata" "$work/out/rpm/"
sign "$@" --armor --detach-sign -o "$work/out/rpm/repodata/repomd.xml.asc" "$work/out/rpm/repodata/repomd.xml"

(cd "$work/debs" && apt-ftparchive packages .) > "$work/out/deb/Packages"
gzip -9 -n -c "$work/out/deb/Packages" > "$work/out/deb/Packages.gz"
(cd "$work/out/deb" && apt-ftparchive -o APT::FTPArchive::Release::Origin=htc-fleet \
	-o APT::FTPArchive::Release::Label=htc-fleet -o "APT::FTPArchive::Release::Description=htc-zygote $version" \
	release .) > "$work/Release"
mv "$work/Release" "$work/out/deb/Release"
sign "$@" --armor --detach-sign -o "$work/out/deb/Release.gpg" "$work/out/deb/Release"
sign "$@" --clearsign -o "$work/out/deb/InRelease" "$work/out/deb/Release"

# Each signature checks with the key alone.
gpg --batch --export "$key" > "$work/key.gpg"
gpgv --keyring "$work/key.gpg" "$work/out/rpm/repodata/repomd.xml.asc" "$work/out/rpm/repodata/repomd.xml"
gpgv --keyring "$work/key.gpg" "$work/out/deb/Release.gpg" "$work/out/deb/Release"
gpgv --keyring "$work/key.gpg" "$work/out/deb/InRelease"

tar --owner=0 --group=0 --numeric-owner --sort=name --mtime=@0 -cf "$out" -C "$work/out" rpm deb
tar -tvf "$out"
