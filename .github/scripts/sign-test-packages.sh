#!/usr/bin/env bash
# For tests: sign the htc-zygote RPMs in a directory with the key that
# test-package-key.sh made in GNUPGDIR, and write the repository indexes
# beside them, signed with it too. GNUPGDIR is removed.
#
#   sign-test-packages.sh GNUPGDIR PKGDIR VERSION
#
# rpmsign, createrepo_c, apt-ftparchive and gpg must be installed.
set -euo pipefail
GNUPGHOME=$1 dir=$2 version=$3
export GNUPGHOME
fpr=$(gpg --batch --with-colons --list-secret-keys | awk -F: '$1 == "fpr" { print $10; exit }')
rpmsign --define "__gpg $(command -v gpg)" --define "_gpg_name $fpr" --addsign "$dir"/htc-zygote-*.rpm
bash "$(dirname "$0")/repo-index.sh" "$dir" "$version" "$fpr"
gpgconf --kill gpg-agent
rm -rf "$GNUPGHOME"
