#!/usr/bin/env bash
# For tests: sign the htc-zygote RPMs in a directory with a key made on the
# spot, write the repository indexes beside them, signed with it too, and put
# its public key in place of keys/htc-fleet-packages*.asc, for htc-fleetd to
# carry.
#
#   sign-test-packages.sh PKGDIR VERSION
#
# rpmsign, createrepo_c, apt-ftparchive and gpg must be installed.
set -euo pipefail
dir=$1 version=$2
GNUPGHOME=$(mktemp -d)
export GNUPGHOME
gpg --batch --quiet --passphrase '' --quick-gen-key 'htc-fleet test packages' rsa3072 sign never
fpr=$(gpg --batch --with-colons --list-secret-keys | awk -F: '$1 == "fpr" { print $10; exit }')
rpmsign --define "__gpg $(command -v gpg)" --define "_gpg_name $fpr" --addsign "$dir"/htc-zygote-*.rpm
bash "$(dirname "$0")/repo-index.sh" "$dir" "$version" "$fpr"
rm -f keys/htc-fleet-packages*.asc
gpg --batch --armor --export "$fpr" > keys/htc-fleet-packages.asc
gpgconf --kill gpg-agent
rm -rf "$GNUPGHOME"
