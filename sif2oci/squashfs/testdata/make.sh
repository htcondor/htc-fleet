#!/bin/sh
# Runs inside an alpine container: builds a small tree and squashfs images of it.
set -eu
apk add -q squashfs-tools attr >/dev/null
mkdir -p /t && cd /t
mkdir -p a/b/c empty
printf 'hello\n' > a/hello
head -c 10000 /dev/zero | tr '\0' 'x' > a/b/big        # 2 full 4K blocks + tail
cp a/b/big a/b/big-copy                                # deduplicated
printf 'tail only\n' > a/b/c/small
ln a/hello a/hello-link                                # a hard link
ln -s ../hello a/b/to-hello
ln -s /etc/passwd abs-link
head -c 12288 /dev/zero > a/sparse                     # three blocks of zeros
mkfifo a/fifo
mknod a/null c 1 3
printf '#!/bin/sh\n' > a/suid; chmod 4755 a/suid
printf 'x' > a/owned; chown 1234:5678 a/owned
long=$(printf 'n%.0s' $(seq 120)); printf 'long\n' > "a/$long"
head -c 5000 /dev/urandom > a/random
chmod 0700 a/b/c
setfattr -n user.test -v yes a/hello
touch -d @1700000000 a/hello a a/b
mksquashfs /t /out/gzip.sqfs -b 4096 -comp gzip -noappend -quiet -mkfs-time 1700000000
mksquashfs /t /out/zstd.sqfs -b 4096 -comp zstd -noappend -quiet -mkfs-time 1700000000
mksquashfs /t /out/plain.sqfs -b 4096 -comp gzip -noI -noD -noF -noX -noappend -quiet -mkfs-time 1700000000
mksquashfs /t /out/xz.sqfs -b 4096 -comp xz -noappend -quiet -mkfs-time 1700000000
mksquashfs /t /out/lz4.sqfs -b 4096 -comp lz4 -noappend -quiet -mkfs-time 1700000000
# apptainer.sqfs: Apptainer's action, a shell, /etc/passwd and no /etc/group
mkdir -p /app/.singularity.d/actions /app/.singularity.d/env /app/bin /app/etc
# The action script's $script and $@ are for the image's shell, not this one.
# shellcheck disable=SC2016
printf '#!/bin/sh\nfor script in /.singularity.d/env/*.sh; do\n    if [ -f "$script" ]; then\n        . "$script"\n    fi\ndone\nexec "$@"\n' > /app/.singularity.d/actions/exec
printf 'export LANG=C\n' > /app/.singularity.d/env/90-environment.sh
printf '#!/bin/sh\n' > /app/bin/sh
chmod 755 /app/.singularity.d/actions/exec /app/bin/sh
printf 'root:x:0:0:root:/root:/bin/sh\n' > /app/etc/passwd
mksquashfs /app /out/apptainer.sqfs -b 4096 -comp gzip -noappend -quiet -all-root -mkfs-time 1700000000 -all-time 1700000000
cd /t && find . -mindepth 1 | sort | while read -r p; do
  t=$(stat -c %F "$p")
  case $t in "regular file"|"regular empty file") s=$(sha256sum "$p" | cut -c1-64) ;; *) s=- ;; esac
  printf '%s|%s|%s|%s|%s|%s|%s\n' "${p#./}" "$(stat -c %f "$p")" "$(stat -c %u "$p")" "$(stat -c %g "$p")" "$(stat -c %s "$p")" "$(readlink "$p" || true)" "$s"
done > /out/manifest.txt
