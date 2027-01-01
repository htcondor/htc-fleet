# htc-seatbelt

`htc-seatbelt` is a `USER_JOB_WRAPPER` for HTCondor execution points on macOS. It runs each job in a Seatbelt sandbox, the profile of htc-fleet's Macs (`macmini/sandbox/job.sb`). It stays outside the sandbox as the job's parent, passes the starter's signals on to the job, exits as the job does, and then ends the processes and System V objects that the job's account left.

It needs no daemon of its own. `SEATBELT_GPU` needs Apple silicon.

## Install

```
go build -o htc-seatbelt ./macmini/cmd/htc-seatbelt
sudo install -d -o root -g wheel -m 755 /opt/htc-seatbelt/bin /opt/htc-seatbelt/etc
sudo install -o root -g wheel -m 755 htc-seatbelt /opt/htc-seatbelt/bin/
sudo codesign -f -s - -o runtime /opt/htc-seatbelt/bin/htc-seatbelt
sudo ln -s htc-seatbelt /opt/htc-seatbelt/bin/htc-seatbelt-admin
```

The hardened runtime (`-o runtime`) keeps a job's `DYLD_` variables from loading code into `htc-seatbelt`, which runs outside the sandbox. A Developer ID signature works too: `codesign -s "Developer ID Application: ..." -o runtime --timestamp`. System Integrity Protection must be on. `htc-seatbelt-admin check` tests both.

Under the name `htc-seatbelt` the program is always the wrapper, and its arguments are the job's command. Under the name `htc-seatbelt-admin` it takes the admin commands:

| Command | What it does |
|---|---|
| `htc-seatbelt-admin check` | Checks the configuration, the accounts of the slots, the signature and the sandbox interface. Prints each problem and exits 1, or prints `ok`. |
| `htc-seatbelt-admin profile` | Prints the sandbox profile that the configuration gives a job. |

## HTCondor's configuration

```
USER_JOB_WRAPPER = /opt/htc-seatbelt/bin/htc-seatbelt

# An account of its own for each slot
SLOT1_USER = slot1
SLOT2_USER = slot2
DEDICATED_EXECUTE_ACCOUNT_REGEXP = slot[0-9]+

ENABLE_SSH_TO_JOB = False
STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS = True
```

`STARTER_ALLOW_JOB_PRE_AND_POST_CMD` must stay `False`, its default. With any of these three set otherwise, `htc-seatbelt` refuses every job. `STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS` needs HTCondor 25.11 or later.

`SLOT<N>_USER` needs the startd to run as root. Each slot's account is one that nobody logs in as, that is not an administrator, and that no other slot shares:

```
sudo dscl . -create /Users/slot1
sudo dscl . -create /Users/slot1 UniqueID 401
sudo dscl . -create /Users/slot1 PrimaryGroupID 20
sudo dscl . -create /Users/slot1 UserShell /usr/bin/false
sudo dscl . -create /Users/slot1 NFSHomeDirectory /var/empty
sudo dscl . -create /Users/slot1 IsHidden 1
```

`htc-seatbelt` matches the whole account name against `DEDICATED_EXECUTE_ACCOUNT_REGEXP`, as if it were written `^(?:...)$`.

## Settings

The settings are HTCondor configuration. `htc-seatbelt` reads `etc/condor_config` in the directory above its own, `/opt/htc-seatbelt/etc/condor_config` in the layout above, if there is one, and otherwise `/etc/condor/condor_config`. It follows `include`, `LOCAL_CONFIG_DIR` and `LOCAL_CONFIG_FILE` as HTCondor does, as the subsystem `STARTER`. It reads neither `CONDOR_CONFIG` nor `_CONDOR_` variables, and `$ENV()` sees an environment with `PATH` alone.

Every file it reads, every `LOCAL_CONFIG_DIR`, the program itself, and every directory above them must belong to root or to the owner of `htc-seatbelt`, must not be writable by group or others (a sticky directory may be), and must have no access control entry that lets another user write. The job's account must own none of them, and must be able to read the files.

| Setting | Default | Meaning |
|---|---|---|
| `SEATBELT_SOFTWARE` | none | Directories of programs that every job may read and run, separated by commas or spaces. Each is an absolute path below a top directory, such as `/opt/sw`. None may be, hold or be inside a directory of HTCondor's own: that of a configuration file, `LOCAL_CONFIG_DIR`, `LOCAL_DIR`, `LOG`, `LOCK`, `RUN`, `SPOOL`, `EXECUTE`, or those of its tokens, passwords and credentials. |
| `SEATBELT_GPU` | `False` | Jobs may use the GPU with Metal. |
| `SEATBELT_NETWORK` | `none` | `none`: no network, not even to the Mac itself. `proxy`: only the local port `SEATBELT_PROXY_PORT`, and `http_proxy`, `https_proxy` and `ALL_PROXY` point there. `full`: outward connections anywhere, and name lookups. |
| `SEATBELT_PROXY_PORT` | `0` | The local port of the proxy, for `SEATBELT_NETWORK = proxy`. |
| `SEATBELT_POSIX_SEMAPHORES` | `False` | Jobs may make POSIX named semaphores whose names begin with `/mp-`. |
| `SEATBELT_MAX_PROCESSES` | `512` | How many processes the job's account may have; `0` for no limit. |
| `SEATBELT_MAX_OPEN_FILES` | `4096` | How many files each process of the job may have open; `0` leaves the limit alone. |
| `SEATBELT_MEMORY_MB` | `0` | The memory of the job's first process, in MB; `0` for no limit. Its children have none. |

It also reads `EXECUTE`, `DEDICATED_EXECUTE_ACCOUNT_REGEXP`, `CONDOR_IDS`, `USER_JOB_WRAPPER`, `SLOT<N>_USER`, the three settings above, and those that name HTCondor's directories. A name that begins with `SEATBELT_` and is not in the table is an error. Nothing in a job's ad or environment changes the sandbox.

With `SEATBELT_POSIX_SEMAPHORES = False`, the locks of Python's multiprocessing fail, and with them its `Lock`, `Queue` and `Pool`. With `True`, each such semaphore stays until the Mac starts again, and macOS has room for 10000 (`kern.posix.sem.max`) on the whole Mac.

## How a job runs

1. The starter runs `htc-seatbelt` as the slot's account, with the job's command as its arguments.
2. `htc-seatbelt` refuses the job if it runs as root, as HTCondor's own account or as `nobody`, if the account does not match `DEDICATED_EXECUTE_ACCOUNT_REGEXP`, if a setting is wrong, if the job's directory is not `EXECUTE/dir_N` or `EXECUTE/dir_N/scratch` of the account, or if this macOS has no sandbox interface.
3. It starts itself again. That process marks every open file but the job's input and output close-on-exec, sets the limits, enters the sandbox and becomes the job. Its limit on core files is 0.
4. If the job does not start, the reason goes to `_CONDOR_WRAPPER_ERROR_FILE` in the job's directory, and the starter puts it in the job's log.
5. `htc-seatbelt` passes SIGTERM, SIGQUIT, SIGINT, SIGHUP, SIGUSR1, SIGUSR2, SIGCONT and SIGTSTP on to the job, and exits with the job's exit code, or by the signal that ended the job.
6. Then it kills the account's processes and removes the account's System V shared memory, semaphores and queues, except if the account is logged in or owns the console, owns `htc-seatbelt` or a file of its settings, or is an administrator, or if a process of the account was started by a process of another user other than launchd, such as another starter. In that case it writes why on the job's error output.

The job's environment is the one that the starter gives, with `HOME` and `CFFIXED_USER_HOME` set to the job's directory, `TMPDIR`, `TMP` and `TEMP` to its `.tmp`, and `USER` and `LOGNAME` to the account.

## What a job can do

- Read, write and run files in its directory.
- Read the system's libraries, frameworks and tools, and run programs from `/bin`, `/usr/bin`, `/sbin`, `/usr/sbin`, `/usr/libexec` and `SEATBELT_SOFTWARE`.
- See and signal its own processes.
- Use Unix sockets inside its directory.
- With `SEATBELT_GPU`, compute on the GPU with Metal, Metal Performance Shaders and MPSGraph.
- Reach the network as `SEATBELT_NETWORK` says.
- With `SEATBELT_POSIX_SEMAPHORES`, make POSIX named semaphores whose names begin with `/mp-`.

## What a job cannot do

- Read or write home directories, `/tmp`, other volumes, HTCondor's files or the keychains.
- See or signal other processes, or list the Mac's processes and sockets.
- Reach Mach services, except the Metal compiler with `SEATBELT_GPU`. The camera, microphone, screen, clipboard, keychain and Apple events sit behind such services.
- Register anything with launchd.
- Read properties of devices in the I/O Registry, except those of the GPU that Metal needs, or NVRAM.
- Use System V shared memory, semaphores or queues.
- Run setuid programs, or set the setuid bit.
- Raise its limits on processes, open files and core files.

## What is not confined

These run as the slot's account without `htc-seatbelt`:

- `condor_ssh_to_job` and interactive jobs. `ENABLE_SSH_TO_JOB = False` turns them off.
- A job's pre and post commands. `STARTER_ALLOW_JOB_PRE_AND_POST_CMD = False` turns them off.
- Transfer plugins that come with a job. `STARTER_DISABLE_USER_SUPPLIED_TRANSFER_PLUGINS = True` turns them off.
- The starter's own file transfer, and the plugins of `FILETRANSFER_PLUGINS`.
- The starter's job hooks, such as `<Keyword>_HOOK_PREPARE_JOB`.
- Commands that the configuration runs: `include command` and a `LOCAL_CONFIG_FILE` ending in `|`. `htc-seatbelt` runs them too, before the sandbox.
- Docker universe and VM universe jobs. The starter does not run them through `USER_JOB_WRAPPER`.

Java universe jobs go through the wrapper; the Java runtime must be in a directory that the job may run programs from.

## The sandbox interface

`htc-seatbelt` calls `sandbox_init_with_parameters` in libSystem, which Apple does not document. On a macOS without it, every job is refused and `check` says so. The hostile job of htc-fleet's tests (`macmini/probe`) checks what the profile denies; it belongs in the tests for each new macOS.
