#!/usr/bin/env bash
# For tests: make a package key on the spot, in the GnuPG home GNUPGDIR, and
# put its public key in place of keys/htc-fleet-packages*.asc, for the
# packages, htc-zygote and htc-fleetd built after it to carry. Then
# sign-test-packages.sh signs with it.
#
#   test-package-key.sh GNUPGDIR
set -euo pipefail
GNUPGHOME=$1
export GNUPGHOME
mkdir -m 700 "$GNUPGHOME"
gpg --batch --quiet --passphrase '' --quick-gen-key 'htc-fleet test packages' rsa3072 sign never
fpr=$(gpg --batch --with-colons --list-secret-keys | awk -F: '$1 == "fpr" { print $10; exit }')
rm -f keys/htc-fleet-packages*.asc
gpg --batch --armor --export "$fpr" > keys/htc-fleet-packages.asc
gpgconf --kill gpg-agent
