# Lending Windows PCs to HTCondor

A Windows PC that nobody is using runs HTCondor jobs in a Linux virtual machine of WSL 2. When somebody comes back, the jobs leave. This is the [Linux execution point](../../linux/README.md), inside a WSL distribution of its own, with a small Windows service beside it. An NVIDIA GPU is lent only where the owner shares it ([The GPU](#the-gpu)).

Status: built; runs in CI on Windows Server 2025, not yet on Windows 11. [Facts and guesses](#facts-and-guesses) says which statements about Windows and WSL come from Microsoft's documentation and which are still guesses; [Tests](#tests) says what has run where.

## What a Windows PC runs

| Process | Account | Started by | Does |
|---|---|---|---|
| `htc-wsl service` | LocalSystem | the Windows service `htc-wsl` | reads the settings; watches the sessions, the input, the power and the routes; runs the link; holds off sleep |
| `htc-wsl session` | the signed-in user | `htc-wsl service`, in each session | reports the session's last input |
| `htc-fleet-tray` | the signed-in user | Windows at sign-in, or the Start menu | the icon in the notification area ([The tray icon](#the-tray-icon)) |
| `wsl.exe -d htc-fleet -u root --exec /usr/lib/htc-wsl/htc-wsl-link` | `htc-fleet` | `htc-wsl service` | carries reports into the distribution and keeps it running |
| `htc-wsl-link` | root in the distribution | `wsl.exe` | writes the reports to `/run/htc-wsl` and the settings to `/etc`, installs htc-zygote, runs its commands |
| systemd, Docker, `htc-zygote` | root in the distribution | systemd | as on Linux |
| `guard`, `watch`, `vpn`, `ep` | containers | `htc-zygote` | the release `chtc-wsl-vpn` |
| the job | a container | `ep` | as on Linux |

`htc-wsl.exe` is one Go program for Windows (`windows/cmd/htc-wsl`), and `htc-fleet-tray.exe` another (`windows/cmd/htc-fleet-tray`). `htc-wsl-link` is a Go program for Linux, in the distribution (`windows/cmd/htc-wsl-link`).

## Accounts

| Account | Has |
|---|---|
| LocalSystem | the service, the settings, `htc-fleet`'s password, the reporting key |
| `htc-fleet` | the distribution's registration and its virtual machine |

`htc-fleet` is a local account made by the installer. It belongs to `Users` only, is hidden from the sign-in screen, and may not sign in locally, over Remote Desktop or over the network; it may log on as a batch job. Its password is random, made by the installer, never shown, and kept encrypted with DPAPI's machine key (`CRYPTPROTECT_LOCAL_MACHINE`) in a file that only SYSTEM and Administrators can read. The service starts `wsl.exe` as `htc-fleet` with `LogonUser` and `CreateProcessAsUser`.

`htc-fleet` cannot read `C:\ProgramData\htc-fleet`, except the distribution's directory `wsl`, and cannot reach the service's pipe. On Windows it reaches what a member of `Users` reaches.

The distribution's `wsl.conf` turns off interop and the mounting of Windows drives, and `htc-wsl` also turns them off in the distribution's registration (`WslConfigureDistribution`). Whether WSL 2 enforces the registration's flags on the Windows side is still to be found out.

## Settings

The settings are HTCondor configuration: `C:\ProgramData\htc-fleet\htc-fleet.conf`, then each file in `C:\ProgramData\htc-fleet\config.d` in name order. `include`, commands and `$ENV()` are refused. `htc-wsl` refuses to start, and the PC takes no jobs, if a file or directory of these, or the file of `AUTH_SSL_CLIENT_CAFILE`, is a link, belongs to anybody but SYSTEM, TrustedInstaller, Administrators or an administrator, or can be changed by anybody else, or if a name that starts with `ZYGOTE_WSL_` is not a setting. `htc-wsl status` lists each setting and the file it comes from.

| Setting | Default | |
|---|---|---|
| `FLEETD_URL` | none | The service, `https` |
| `AUTH_SSL_CLIENT_CAFILE` | none | The absolute path of a file of certificate authorities, in PEM, trusted for the service besides Windows' |
| `ZYGOTE_WSL_WHILE_LOGGED_IN` | `True` | `True`: jobs also run while somebody is signed in and has not used the PC for `StartIdleTime`. `False`: only while nobody is signed in. |
| `ZYGOTE_WSL_ON_BATTERY` | `False` | Jobs on battery power |
| `ZYGOTE_WSL_KEEP_AWAKE` | `True` | Hold off sleep while a job runs |
| `ZYGOTE_WSL_USERS_MAY_PAUSE` | `True` | Anybody at the PC's screen may pause and resume |
| `ZYGOTE_WSL_SELF_UPDATE` | `False` | `True`: take signed packages of `htc-wsl` from the service. `False`: IT's tools update it. |
| `ZYGOTE_WSL_MEMORY_MB` | half the PC's memory | The virtual machine's memory |
| `ZYGOTE_WSL_PROCESSORS` | all | The virtual machine's processors |
| `ZYGOTE_WSL_SWAP_MB` | `0` | The virtual machine's swap |
| `ZYGOTE_WSL_DISK_GB` | `64` | The largest the distribution's disk may grow, from its first start |
| `ZYGOTE_WSL_MEMORY_RECLAIM` | `dropCache` | `disabled`, `gradual` or `dropCache`: how the virtual machine gives cached memory back |
| `ZYGOTE_WSL_VM_IDLE_TIMEOUT` | `60000` | Milliseconds that the virtual machine runs without a distribution |
| `ZYGOTE_WSL_INSTANCE_IDLE_TIMEOUT` | `-1` | Milliseconds that the distribution runs without a WSL command; `-1` is forever |
| `ZYGOTE_WSL_GPU` | `True` | `False`: the virtual machine has no GPU, whatever the owner sets |

An empty value is the default. Each of these files is copied into the distribution when `htc-wsl` starts and within 30 seconds of a change: `htc-fleet.conf` as `/etc/htc-zygote/config.d/20-windows-00-htc-fleet.conf`, and `config.d\NAME` as `20-windows-10-NAME`. htc-zygote reads them as on Linux, `FLEETD_URL` and `FLEET_RELEASE_KEYS` among them, and leaves the `ZYGOTE_WSL_` settings to `htc-wsl`. The certificate authorities of `AUTH_SSL_CLIENT_CAFILE` go to `/etc/htc-zygote/windows-ca.pem`, and `20-windows-90-ca.conf` names that file for htc-zygote, after the files from Windows; both go when the setting does. `20-windows-00-allow-gpus.conf` sets `ZYGOTE_ALLOW_GPUS = True` before the files from Windows, for distributions imported when `10-wsl.conf` set it False; a component that asks for the GPU starts without it when Windows lends none. `htc-wsl`'s own reports to fleetd trust them too. The release's settings (`StartIdleTime`, `HTC_EP_JOB_NETWORK` and the others of `linux/release/variables.info`) are set in the machine's profile in fleetd.

The installer writes `config.d\00-install.conf` from its properties `FLEETD_URL` and `FLEET_RELEASE_KEYS`, the only two:

```
# Written by the installer from its properties; it writes this file again on each install.
FLEETD_URL = https://fleet.example.org
FLEET_RELEASE_KEYS = ml-dsa-87:...
```

IT's other settings are files in `config.d`, such as `50-site.conf`, which Intune or Configuration Manager can place.

### What htc-wsl writes

`htc-wsl` writes these WSL files from the settings each time it starts the distribution. Nobody edits them; a change is lost at the next start.

`/etc/wsl.conf` in the distribution, through the link:

```
[boot]
systemd=true
[automount]
enabled=false
mountFsTab=false
[interop]
enabled=false
appendWindowsPath=false
[gpu]
enabled=true
[user]
default=root
```

`.wslconfig` in `htc-fleet`'s profile:

```
[wsl2]
memory=<ZYGOTE_WSL_MEMORY_MB>MB
processors=<ZYGOTE_WSL_PROCESSORS>
swap=<ZYGOTE_WSL_SWAP_MB>MB
defaultVhdSize=<ZYGOTE_WSL_DISK_GB>GB
vmIdleTimeout=<ZYGOTE_WSL_VM_IDLE_TIMEOUT>
networkingMode=nat
localhostForwarding=false
guiApplications=false
nestedVirtualization=false
gpuSupport=<ZYGOTE_WSL_GPU>
[general]
instanceIdleTimeout=<ZYGOTE_WSL_INSTANCE_IDLE_TIMEOUT>
[experimental]
autoMemoryReclaim=<ZYGOTE_WSL_MEMORY_RECLAIM>
```

The lines without a setting are fixed. Once no job runs, a changed `wsl.conf` restarts the distribution (`wsl --terminate htc-fleet`); a changed `.wslconfig` also restarts the virtual machine: after `wsl --terminate`, `htc-wsl` waits for WSL to stop the idle machine, `ZYGOTE_WSL_VM_IDLE_TIMEOUT` and 15 seconds, or runs `wsl --shutdown` as `htc-fleet` when that is `-1`.

## The distribution

`htc-fleet` is imported, the first time the service starts, from a root file system that the package carries (`windows/distro/Dockerfile`, built by `make windows`): Debian 13 with systemd, Docker, NVIDIA's container toolkit, nftables, `unattended-upgrades`, `htc-wsl-link` and a copy of htc-zygote. It lives in `C:\ProgramData\htc-fleet\wsl`, which only SYSTEM, Administrators and `htc-fleet` can read. Its `/etc/htc-zygote/config.d/10-wsl.conf` allows the binds of `/run/htc-wsl` and the GPU, and `/etc/htc-zygote/htc-zygote.conf` is the root configuration. When the settings from Windows first arrive, the link runs `htc-zygote install` from the copy, and `htc-zygote reload` when they change; if that fails it tries again, 2 seconds later at first and at most a minute apart, and `htc-wsl status` shows the problem. After that htc-zygote updates itself as on Linux.

`htc-wsl` is an automatic service. At boot it starts `wsl.exe` as `htc-fleet` and keeps it running: when it exits, it starts it again after 5 seconds, then 10, up to 5 minutes. The running `wsl.exe` and `instanceIdleTimeout=-1` keep the distribution up while nobody is signed in.

## The owner

"Owner" is whoever uses the PC, at its screen or over Remote Desktop.

`htc-wsl session` runs in every connected session with a user, started by the service on the session's desktop with the user's token, and again if it ends. The service logs each helper that starts, cannot start (with the error) or ends (with its exit status), the sessions that cannot be listed, and a report from a session that it does not follow, and passes those lines on to the distribution's log and so to fleetd; a line that recurs is logged again at most every 30 minutes, with how many times it was left out. Every second it reads `GetLastInputInfo` and tells the service over the service's named pipe; the service files each report under the session of the token that sent it. Every 5 seconds it also asks `SHQueryUserNotificationState`, which answers only in the user's session, and reports `FullScreen = True` for `QUNS_BUSY` (a full-screen program, or presentation settings), `QUNS_RUNNING_D3D_FULL_SCREEN` and `QUNS_PRESENTATION_MODE`. A helper ends a minute after the service is gone.

The service follows sessions through `SERVICE_CONTROL_SESSIONCHANGE` and lists them with `WTSEnumerateSessions` every 5 seconds:

| | Counts as |
|---|---|
| Input in any session | its age is the owner's idle time |
| A session that appears | input |
| An unlocked, connected session with no report for 10 seconds since its last report or its arrival, or sessions that cannot be listed | cannot be seen: `OwnerIdleSeconds` is `undefined` and `OwnerUnseenReason` says why, unless the owner is known to be here |
| A locked or disconnected session | signed in, not using the PC |
| Windows shutting down | the owner is here |
| Signed in, with `ZYGOTE_WSL_WHILE_LOGGED_IN = False` | the owner is here |
| Battery power, with `ZYGOTE_WSL_ON_BATTERY = False` | jobs must leave |
| A metered network: the internet connection's cost (WinRT `NetworkInformation`, or else `INetworkCostManager`) is fixed or variable, roaming, or near or over the data limit | no job starts |

It also measures the processor time that Windows spends outside htc-fleet's virtual machine, as `OwnerLoad`: all processors' busy time less that of htc-fleet's processes, in processors, averaged over the last minute as on Linux. It is `undefined` until the readings span 10 seconds, and again after a reading fails or the busy time goes back. A process of ours counts from the first reading that has it, and one that ends leaves its last 5 seconds to the owner. They are found, every 5 seconds, by account, not by name, because the owner may run WSL, Docker Desktop, Windows Sandbox or Hyper-V machines of their own, whose processes have the same names:

- WSL grants each virtual machine it starts access to the disks it attaches (`HcsGrantVmAccess`), which adds the machine's virtual account, `NT VIRTUAL MACHINE\<VM ID>` (a SID starting `S-1-5-83-1-`), to the disk's access control list. Those accounts on `C:\ProgramData\htc-fleet\wsl\ext4.vhdx` are htc-fleet's machines.
- The machine's worker, `vmwp.exe`, runs as that account. Its memory process, `vmmem` or `vmmemWSL`, does too, or else has the worker as its parent.
- Processes that run as `htc-fleet`, such as `wsl.exe`, are htc-fleet's; so are `vmcompute.exe` and `wslservice.exe`, which serve every machine.

Without a running worker and memory process of ours, `OwnerLoad` leaves out the processes that every WSL machine runs as, by name (`vmmem*`, `vmwp.exe`, `wsl.exe`, `wslhost.exe`, `vmcompute.exe`, `wslservice.exe`), and the log says so. The GPU fails closed instead (see [The GPU](#the-gpu)).

Every 5 seconds, and at once on a change, the service sends a report that `htc-wsl-link` writes to `/run/htc-wsl/owner`:

```
OwnerIdleSeconds = 1234
OwnerLoad = 0.4
OwnerOnBattery = False
NetworkMetered = False
Sessions = 1
GPUMeasurementOK = True
OwnerGPUIdleSeconds = 1834
OwnerFullScreen = False
GPUTotalMemoryMB = 12288
OwnerGPULoad = 0.07
OwnerGPULoadPeak = 0.31
OwnerGPUVideoLoad = 0.00
OwnerGPUMemoryMB = 612
FleetGPUMemoryMB = 0
Time = 81234.56
```

The GPU's lines are in [The GPU](#the-gpu). `OwnerUnseenReason`, only when `OwnerIdleSeconds` is `undefined`, says why, such as `the session of PC\user does not report its input`; `owner-probe` adds it to the `unseen` reason, which makes jobs leave and fleetd show that whether the owner uses the PC cannot be seen, not that the owner uses it. An older service leaves it out, and the reason is then only that the owner's activity cannot be seen. `Time` is the distribution's uptime when the file was written. The link deletes the file when its standard input closes. In `chtc-wsl` releases, `watch` reads this file in place of the desktop, the terminals and the GPU. A missing file, or one 15 seconds old, counts as the owner being here. `owner-probe` decides as on Linux, makes jobs leave on `OwnerOnBattery`, and starts none on `NetworkMetered`. The distribution's own network does not count.

## The GPU

WSL 2 lends the virtual machine the PC's GPU through paravirtualization: `/dev/dxg`, and Windows' GPU libraries in `/usr/lib/wsl`. Three switches must all be on before a job gets an NVIDIA GPU:

| | Who | Off |
|---|---|---|
| `ZYGOTE_WSL_GPU` | the PC's administrators | `.wslconfig` has `gpuSupport=false`: the virtual machine has no GPU |
| `ZYGOTE_ALLOW_GPUS` in `10-wsl.conf` | the distribution, `True` | htc-zygote refuses releases that ask for the GPU |
| `HTC_EP_SHARE_GPU`, a release setting | the owner, on the machine's page where the profile lets them, or the profile | the execution point advertises no GPU and gives none to jobs |

htc-zygote counts a GPU when `/usr/lib/wsl/lib` has NVIDIA's `libcuda.so`, which WSL mounts only when the virtual machine has a GPU, and NVIDIA's `nvidia-container-runtime-hook` is installed; `/dev/dxg` is always there. Docker gives the `ep` container the GPU through that hook (`--gpus`), and the docker wrapper gives it to a job that HTCondor assigned it to. A PC that shares its GPU runs jobs that ask for none beside one that has the GPU, in one partitionable slot; a Spark runs only GPU jobs.

In WSL, a GPU that fails the self-test's job is dropped, not the PC: the test runs again without it, `HTC_EP_GPU_BROKEN = true` turns off the startd's GPU detection, and `GpuJobsReason` says why. Jobs without the GPU run.

### The owner's use of the GPU

`nvidia-smi` in WSL cannot see Windows' processes, so the service measures the owner's use of the GPU on Windows, while `ZYGOTE_WSL_GPU` is `True`:

1. It lists the GPU adapters with DXGI at start, every minute, and within 10 seconds when the counters name an adapter it did not list. An adapter still not listed then, such as an NPU, is left alone. It lends the one NVIDIA (`VendorId` `0x10DE`) hardware adapter; on a PC with two or more it lends none, since a job could not be told which it gets.
2. Every 2 seconds it reads, through PDH, `\GPU Engine(*)\Utilization Percentage` and `\GPU Process Memory(*)\Local Usage`, whose instances are named `pid_N_luid_0xH_0xL_phys_N_eng_N_engtype_X`, and keeps the lent adapter's. Utilization Percentage is PDH's own rate; the raw `Running Time` has no documented unit.
3. It sums each engine over the processes that use it, apart from htc-fleet's machine's processes ([The owner](#the-owner)), at most 100%, and takes the busiest engine but video as the owner's load, and the busiest video engine (decode, encode, processing) apart. The owner's memory is the sum of `Local Usage` over their processes but `dwm.exe` and `explorer.exe`.

The owner counts as using the GPU heavily when any of these holds; heavy use ends after 2 minutes below half of each:

| | Heavy |
|---|---|
| The owner's load, one 2-second sample | 25%, twice in a row |
| The owner's load, the mean over a minute | 10% |
| The owner's memory on the GPU | 1 GB, or 15% of the GPU's if more |
| A session shows a program full screen | yes |

Video does not count, nor the jobs' own use. `GPUMeasurementOK` is `False`, and counts as heavy use, when the counters cannot be read, list no engine of any adapter, or for three samples in a row have more than a quarter of instances without a value or with a name of another form; when the lent adapter disappears; when htc-fleet's machine's processes are not found; when a session in use does not say whether it is full screen; or when the last sample is older than 15 seconds. Heavy use ends 2 minutes after the doubt does.

| In `/run/htc-wsl/owner` | |
|---|---|
| `GPUMeasurementOK` | whether the owner's use can be told |
| `GPUMeasurementReason` | why not, when not |
| `OwnerGPUIdleSeconds` | since heavy use last ended, or since the service started; 0 while it cannot be told |
| `OwnerFullScreen` | a session shows a program full screen |
| `GPUTotalMemoryMB` | the GPU's dedicated memory |
| `OwnerGPULoad`, `OwnerGPULoadPeak` | the owner's load: the mean over a minute, and the highest sample in it (0 to 1) |
| `OwnerGPUVideoLoad` | the owner's video load, the mean over a minute |
| `OwnerGPUMemoryMB`, `FleetGPUMemoryMB` | the owner's memory on the GPU (as above) and the jobs' |

Without an NVIDIA GPU, with several, or with `ZYGOTE_WSL_GPU = False`, the report has `GPUMeasurementOK = False` and the reason only. While the measurement fails, the load and memory lines are left out. `htc-wsl status` shows the same, and the jobs' load.

`watch` passes these on, and `owner-probe` publishes `GpuJobsMayStart` once `OwnerGPUIdleSeconds` reaches `StartIdleTime` with `GPUMeasurementOK = True` and `OwnerFullScreen = False`, and `GpuJobsMustLeave` when `OwnerGPUIdleSeconds` is below 60 or the measurement fails; what is missing counts as use. From a game's start, a job with the GPU is told to leave after two samples and the report's way through the service, `watch`, `owner-probe` and the startd, each every 5 seconds: within about 25 seconds.

Not measured: NVML's device totals as a cross-check, the display's power state, and `DISPLAY` power requests.

## Sleep and power

- While a job runs and `ZYGOTE_WSL_KEEP_AWAKE` is `True`, the service holds a `PowerRequestSystemRequired` power request; at no other time.
- Sleep that a person asks for stops the virtual machine with Windows.
- On `SERVICE_CONTROL_PRESHUTDOWN` the service reports the owner as here, waits up to 15 seconds for that report to go out, and stops.
- A PC that sleeps takes no jobs. Its power plan must keep it awake during the hours it is lent.

## The network

WSL runs in NAT mode. The distribution's only route leads to the Windows host, which sends packets on through its own routes.

`guard` does in the distribution what it does on Linux: jobs and `ep` leave only through a gateway, never to the virtual machine's networks, the gateway itself, private ranges or port 25, and never over IPv6. In WSL the only gateway is the Windows host. `chtc-wsl` releases add Windows' side:

1. The service reads Windows' IPv4 routes and addresses, and follows their changes.
2. It sends them at once on a change, and every 5 seconds. The link writes `/run/htc-wsl/host`:

   ```
   HostAddresses = 128.104.10.5, 172.28.0.1
   HostNets = 128.104.10.0/24, 10.0.0.0/8, 172.28.0.0/20
   DefaultRouteOK = True
   NetworkingMode = nat
   Time = 81234.56
   ```

   `HostNets` holds the destination of every route that is not a default route: the networks Windows is directly on, and those that a VPN adds. `DefaultRouteOK` is `True` when Windows' best default route leaves through a hardware interface, and `False` for a VPN that takes all traffic, or when it cannot tell.
3. `firewall` adds `HostAddresses` and `HostNets` to the networks it refuses. It keeps the gateway in its list of gateways only while the file is less than 15 seconds old, `DefaultRouteOK` is `True` and `NetworkingMode` is `nat`; otherwise nothing leaves through it, and only the exceptions are reachable. `guard` checks every 5 seconds.

The exceptions: the pool's port 9618 from `ep`, the name servers on port 53, `HTC_EP_ALLOWED_NETWORKS`, and, in the VPN releases, the broker on its port from `ep`, as on Linux.

A network that Windows joins is reachable from the distribution until the service hears of the change and `guard` loads new rules.

The default release is `chtc-wsl-vpn`, with `HTC_EP_JOB_NETWORK = vpn`: jobs reach only the broker, through `ep`. `chtc-wsl` has `nat` and `none`. Both mount `/run/htc-wsl` into `guard` and `watch` without creating it, so that neither starts, and no job runs, before the link has run.

Hyper-V firewall rules apply to every WSL virtual machine on the PC, the owner's own included. `htc-wsl` does not change them.

## Reporting when the distribution fails

The service has an ML-DSA-87 key of its own, `C:\ProgramData\htc-fleet\state\reporting.key`, made at installation; only SYSTEM can read it. Its public key goes into `/run/htc-wsl/machine` as `ReportingKey`, for htc-zygote to give fleetd. When the link has not run for 15 minutes, the service posts a report to `FLEETD_URL/api/v1/distress`, at most once in 6 hours, and again 15 minutes later if it could not: the key, the time, a nonce, the host name, serial number, model and Windows build, what failed and the last 50 lines of its log, signed with the key (`windows/service/distress.go`, which also has the check for fleetd). fleetd takes them from the key that the machine gave when it enrolled, and gives the key no other use ([fleetd](../../docs/fleetd.md#windows-pcs)).

## Enrolling

htc-zygote in the distribution enrolls as on Linux, with the device flow. `htc-wsl enroll` shows the address and the code; addresses that are not under `FLEETD_URL` are replaced. `htc-wsl connect` first waits for the distribution, as the one-line installer does, and then, if the PC is not enrolled, enrolls it and opens the address in the default browser of the person at the screen, never elevated: an elevated `connect` asks the desktop's Explorer to open it (`IShellWindows::FindWindowSW` for the desktop, then `ShellExecute` of its `Shell.Application`), or else runs `rundll32 url.dll,FileProtocolHandler` with the token of the process that owns the shell's window. It opens only https addresses under `FLEETD_URL`. With `-window`, which the setup program gives, or with neither a console nor a standard output, it shows a task dialog instead of text: the wait with the time so far, then the code in large type with a button that opens the page and the address for another device, then that the PC is connected, or what failed with the details behind Show details and a button that copies them. For machines that IT installs, `htc-wsl key` prints the thumbprint for fleetd's [lists of known machines](../../docs/fleetd.md#lists-of-known-machines). The service passes Windows' serial number, model and host name to the distribution in `/run/htc-wsl/machine`, and htc-zygote reports them.

## Installing

### Requirements

- Windows 11, version 22H2 or later (build 22621), x64
- WSL 2.0.9 or later, installed for every account (WSL's MSI, in `C:\Program Files\WSL`). WSL's package from the Microsoft Store is registered for each person who installs it, and `htc-fleet` is not one of them: `wsl --import` as `htc-fleet` then fails with `Wsl/E_ACCESSDENIED`.
- Virtualization on in the firmware
- The policy "Allow the Windows Subsystem For Linux" not disabled

A default networking mode set by policy to something other than NAT makes `guard` refuse jobs.

### The one-line installer

In an administrator's PowerShell:

```
irm https://fleet.example.org/install.ps1 | iex
```

fleetd serves `install.ps1` (`installer/install.ps1.in`, filled in by `installer.RenderWindows`) with its address, its release keys, and the MSI's address and SHA-256 in it. The script takes no arguments. Steps 1 to 4 are `installer/wsl.ps1`, which the setup program runs too. It

1. prints "Checking Windows and WSL." and checks that it runs as an administrator, on Windows build 22621 or later, x64;
2. stops if the hypervisor does not run and the firmware says that virtualization is off (`Win32_ComputerSystem.HypervisorPresent`, `Win32_Processor.VirtualizationFirmwareEnabled`);
3. installs WSL from WSL's latest release on GitHub (signed by Microsoft) when `wsl --version` does not answer, or with `wsl.exe --install --no-distribution` if that fails (on build 26300, Windows' own `wsl.exe` installs WSL from a console, but run by the setup program it says that WSL is not installed and exits 1), runs `wsl --update` when it is older than 2.0.9, and turns on `VirtualMachinePlatform` when it is off; if Windows must restart (`VirtualMachinePlatform` is `EnablePending`), it registers a task that runs it again, elevated, at the person's next sign-in, asks, and restarts;
4. when WSL is not installed for every account (no `C:\Program Files\WSL\wsl.exe`), says for whom the Store's package is registered (`Get-AppxPackage -AllUsers`), and installs the x64 MSI of WSL's latest release on GitHub, if Microsoft signed it; if that fails it warns and goes on, and the service says what it finds;
5. downloads the MSI, checks its SHA-256, and installs it with `FLEETD_URL` and `FLEET_RELEASE_KEYS`;
6. waits up to 10 minutes until `htc-wsl status` answers and no restart of the distribution is due, printing what the service does (its `Step`) when that changes and every 15 seconds; it stops early when the status has `What to do`, or the same `Problem` for 3 minutes, and then prints the status, the end of `htc-wsl.log`, `wsl --version` and `wsl --status`;
7. runs `htc-wsl enroll` if the PC is not enrolled and it has a console.

It does not throw or exit: when it fails it prints why in red and sets `$LASTEXITCODE` to 1.

When `wsl --import` fails, the service looks at what could have kept WSL from `htc-fleet`: whether WSL is installed for every account, for whom the Store's package is registered (`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Appx\AppxAllUserStore`), WSL's policies (`HKLM\SOFTWARE\Policies\WSL`), whether `htc-fleet` can read the root file system and write in `wsl`, whose files are in `wsl`, and controlled folder access. It gives `htc-fleet` back its access to `wsl` and the root file system and tries once more if that was missing, logs what it found, and puts the cause in plain words in `Problem`, and what to do in `What to do`, of `htc-wsl status` (`windows/wsl/importcheck.go`).

Running it again upgrades.

### The setup program

`htc-fleet-setup-VERSION-x64.exe` is a WiX 5 bundle (`windows/msi/htc-fleet-setup.wxs`) with WiX's standard window (`windows/msi/setup-theme.xml`). It is the same file for every fleet: its first page asks for the fleet's address, which the fleet's page for adding a Windows PC shows, and the release keys are the build's (`keys/ci.pub` and `keys/offline.pub`), as in the Mac package; either may endorse a fleet's own key. Silently:

```
htc-fleet-setup-1.2.3-x64.exe SERVICE=https://fleet.example.org /quiet /norestart /log setup.log
htc-fleet-setup-1.2.3-x64.exe /uninstall /quiet
```

The first page checks the address before Install, which asks for an administrator: Next shows the page again with the address that setup will use (a host name alone gets `https://`), or with why it does not pass, under the field; on a PC that has `00-install.conf`, an empty address keeps its fleet. The checks are Burn conditions in the theme, which `windows/setup/theme_test.go` evaluates against `wsl.FleetAddress`; `htc-wsl prepare` and `htc-wsl setup` check the address again with `wsl.FleetAddress`. After the prompt, `prepare` brings the setup window to the front.

It refuses to start before Windows build 22621 ("Windows 10 cannot run it") and on processors that are not x64. Windows asks for an administrator once. Its chain:

1. `htc-wsl prepare`, from a copy of `htc-wsl.exe` in the bundle, on each install. It checks the address (https or a host name alone, a host and a path, nothing to quote), or with none that the PC already has `00-install.conf`, then runs `installer/prepare.ps1.in`, steps 1 to 4 of the one-line installer, in Windows PowerShell. It exits with 3010 when Windows must restart; setup then restarts Windows, or with `/norestart` leaves that to the person, and carries on after the next sign-in of an administrator. When it stops, it says why in a message box while the window shows, and in its log, `NAME_000_Prepare.log` beside setup's `NAME.log`.
2. The MSI, with `FLEETD_URL` and `FLEET_RELEASE_KEYS` if an address was given; without one the PC keeps its settings, which is how a new setup program upgrades. Settings, Apps lists HTC Fleet once, for the setup program (`ARPSYSTEMCOMPONENT`).

Its last page has "Connect this PC", which runs `htc-wsl connect -window` as an administrator, from the path that the MSI writes to `HKLM\SOFTWARE\HTC Fleet`, `Program`. `htc-wsl.exe` is a console program whose manifest (`windows/cmd/htc-wsl/htc-wsl.manifest`, linked in as `rsrc_windows_amd64.syso`, which `go generate` writes) asks for Common Controls 6 and for no console of its own (`consoleAllocationPolicy` `detached`, from Windows 11 24H2): from a terminal it writes there, and the setup program, which starts it with `CreateProcess` and no flags, shows no console. Before 24H2 Windows makes one anyway, and `connect -window` frees it at once. Without a console, `htc-wsl` writes to `NUL`, and `prepare` runs PowerShell with `CREATE_NO_WINDOW`. Microsoft's WSL comes from where the one-line installer gets it: WSL's latest release on GitHub, or `wsl --install`. The release workflow's job `windows-sign` signs, with Azure Artifact Signing, `htc-wsl.exe` and `htc-fleet-tray.exe`, the MSI, the bundle's engine (`wix burn detach` and `reattach`), then the bundle; until it is set up, the release has the files unsigned, named `-x64-unsigned` (see `docs/releasing.md`). `htc-fleetd` serves the setup program of its release beside the MSI, at `/download/packages/NAME`, and the Add a machine page offers it for download, with the fleet's address to paste and the silent command line.

### The package

`htc-fleet-wsl-VERSION-x64.msi`, built with WiX 5 (`windows/msi`), holds `htc-wsl.exe`, `htc-fleet-tray.exe` and the distribution's root file system in `C:\Program Files\htc-fleet`, and adds that directory to `PATH`. It adds the tray to the Start menu, as HTC Fleet, and to `HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Run`, as `"...\htc-fleet-tray.exe" -signin`. It is signed with the setup program. Silently:

```
msiexec /i htc-fleet-wsl-1.2.3-x64.msi /qn FLEETD_URL=https://fleet.example.org FLEET_RELEASE_KEYS=ml-dsa-87:...
```

It runs `htc-wsl setup`, which makes the directories, `htc-fleet` (with a new password each time), the reporting key and `00-install.conf`, then installs and starts the service, which imports the distribution. Its version, which the setup program shares, holds the release candidate in its third number, so that each release upgrades the one before: v0.1.1-rc.18 is 0.1.1018, v0.1.1 is 0.1.1999 and v0.1.2-rc.1 is 0.1.2001 (`windows/msi/version.ps1`, and `release.WindowsInstallerVersion` with its tests); Settings, Apps shows that number. An MSI first removes the one installed before it, or a rebuild of the same version, as an upgrade, so none of the uninstall's actions run; a newer setup program removes the older one after that, and finds nothing of it left to uninstall. A newer MSI replaces `htc-wsl.exe` and keeps the distribution, its enrollment and its state. It restarts the service, which, before it starts the link, makes the distribution's link the package's: it reads `usr/lib/htc-wsl/htc-wsl-link` from the root file system that the package carries, and runs, through `wsl.exe` as root, a shell script that takes it on its standard input. If the distribution's link has the same SHA-256, the script changes nothing. Otherwise it writes the new one to `/usr/lib/htc-wsl/.htc-wsl-link.new`, checks its digest, syncs it and renames it over the link. This needs no restart of the distribution and stops no job; the new link runs from that start of the link on. The script is one line, and `wsl.exe` passes it as one argument. The service keeps the link it read until the root file system changes. An Uninstall or a restart that comes during the check stops it. The service logs a replacement, and a failure, after which the link that is there runs and the service checks again when it next starts the link, at most once every 10 minutes; once the link is known to be the package's, it checks again only when it starts again. Until the link is known to be the package's, only administrators may pause and resume: an older link would not pass on the account at the screen. htc-zygote in the distribution updates itself as on Linux, and Debian's security updates come through `unattended-upgrades`.

### Removing

Uninstalling, but not upgrading, runs `htc-wsl unregister` before the service stops: it starts the service if the installer's Restart Manager has stopped it, and asks it, over its pipe, to stop the link for good and, as `htc-fleet`, run `htc-zygote remove` in the distribution, `wsl --unregister htc-fleet` and `wsl --shutdown`. Only LocalSystem may ask. After the service stops, `htc-wsl remove` deletes `htc-fleet`, its profile and `C:\ProgramData\htc-fleet`; it reads `htc-fleet`'s registry to see whether the distribution is still registered, and if so runs those three commands itself. What Windows still has in use it tries again for a minute; what stays is listed in `C:\ProgramData\htc-fleet\log\remove.log`, with what the service said and where each process ran, and in an error from the source `htc-wsl` in the Application event log, and the uninstall ends all the same. Each `wsl.exe` command that `htc-wsl` runs as `htc-fleet`, all but the link, starts with an empty `lpDesktop`, and so gets the window station of `htc-fleet`'s logon session and not that of the process that runs it.

## Owner controls

| `htc-wsl ...` | |
|---|---|
| `status` | Whether the distribution runs, and while it does not what the service does (`Step`), its problem and what to do; jobs, the owner, a pending restart, each setting and where it comes from, then `htc-zygote status` |
| `glance` | How the PC stands for the person who asks, as the Glance of a Mac's console socket in JSON on one line (see below) |
| `pause`, `resume` | As `htc-zygote pause` and `resume` for an administrator; for anybody else, as `htc-zygote pause -screen SID` and `resume -screen SID` with their account's SID |
| `logs` | The last 200 lines of `htc-wsl`'s log |
| `enroll`, `key` | As htc-zygote's |
| `connect` | Waits for the distribution, then enrolls the PC and opens the page for the code |
| `restart [-vm] [-force]` | Stops the distribution and starts it again, as for new settings: `wsl --terminate htc-fleet` as `htc-fleet`, and with `-vm` WSL's virtual machine too. htc-zygote restarts and its containers stop. It needs `-force` while jobs run, and while the link has not said whether they do; the service checks again when it begins. With `-vm` and `ZYGOTE_WSL_VM_IDLE_TIMEOUT` not `-1`, it waits as for new settings and says that it cannot see whether the machine stopped; the machine still counts as needing a restart for new settings. The service logs who asked, and the line reaches the distribution's log once it runs again |

Administrators may run all of them; other signed-in users `status` and `glance`, and `pause` and `resume` from the session at the PC's screen, Windows' active console session (`WTSGetActiveConsoleSessionId`), while `ZYGOTE_WSL_USERS_MAY_PAUSE` is `True`. An administrator's pause is root's, and only an administrator lifts it. Anybody else's is a pause at the screen, as on a Mac: htc-zygote records their SID, and a resume at the screen, by whoever is there, lifts it. The tray icon runs `glance`, `pause` and `resume` ([The tray icon](#the-tray-icon)).

`glance` asks htc-zygote, through the link, for root's glance (`htc-zygote glance`), which names the account at the screen that paused in `screen_pauser`. One answer serves every client for 3 seconds, until the link changes, or until a pause or resume. Only one glance runs in the distribution at a time, and clients that ask meanwhile wait for its answer. The service answers each client as its account sees it: `paused_by` is `you` for the account that paused, and `screen_pauser` is left out. The service adds `switch_off`, why the client may not pause or resume: not an administrator and `ZYGOTE_WSL_USERS_MAY_PAUSE` is `False`, or not in the session at the screen. While htc-zygote cannot answer, the service answers itself: `not-working`, its problem or step as the reason, what to do as the note, the fleet, the connection and the machine's page as htc-zygote last gave them, and a `switch_off`. When the link is older and has no `glance`, the reason says so. When htc-zygote is older, the service makes the glance from `htc-zygote status -json` (the link's `overview`), with a note that htc-zygote is older, and `switch_off` for anybody but administrators: an older htc-zygote has no `-screen`, and a `pause` or `resume` at the screen says so. The link passes a SID only to `glance`, `pause` and `resume`, and only one of the form `S-1-` and numbers. A client gives one command at a time on its connection; a second gets "one command at a time". `htc-wsl` and the tray connect for each command, and the link runs commands side by side, so a glance never holds up another client's command. A command that is stopped, or whose console closes, stops in the distribution too; `restart` stops only while it waits for the service, and once it has begun it completes. Owners' documentation: [Windows PCs](../../docs/windows.md).

### The tray icon

`htc-fleet-tray.exe` shows in the notification area what the Mac's menu bar app shows, from `glance`. It is a Go program for the GUI subsystem (`-H windowsgui`) that calls Windows' API itself (`windows/tray`): `Shell_NotifyIconW` with `NOTIFYICON_VERSION_4`, a hidden top-level window that hears `TaskbarCreated` and adds the icon again when Explorer restarts, and `TrackPopupMenuEx` for the menu, on a left or right click or the keyboard. It shows no notifications. What the menu, the icon and the tooltip show is worked out in Go without Windows (`menu.go`), as the Mac app's `Glance` (`internal/glance`), and tested on any machine.

| Item | Shown | Does |
|---|---|---|
| The state, bold, then the reason and the note | always; "Connected to HOST" first while connected | nothing |
| Connect this PC… | not connected, not waiting for staff, not enrolled elsewhere; or while the service cannot be asked | runs `htc-wsl connect -window` as an administrator (`ShellExecuteW` `runas`), from `HKLM\SOFTWARE\HTC Fleet`, `Program` |
| Pause lending, Resume lending | connected, the switch not off (`switch_off`) and not an administrator's pause | `pause` or `resume` over the pipe; a refusal shows in a message box |
| Open machine page | `machine_page` is https and under the fleet's address | opens it in the browser |
| Open at sign-in | always, checked when on | the person's own choice, below |
| Quit HTC Fleet | always | ends the tray until the next sign-in or a start from the Start menu |

The icon is the HTCondor mark with a badge for the state: a check for lending, a pause for paused, an exclamation mark for not working, a clock for waiting, a cross for not connected, and the cross too while the service does not answer. Each comes in white for a dark taskbar and near-black for a light one (`SystemUsesLightTheme` in `HKCU\Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`), at 16, 20, 24 and 32 pixels; `LoadIconMetric` picks the size. `windows/tools/tray-icons` draws them and `windows/tools/rsrc` links them into `rsrc_windows_amd64.syso` with the manifest (Common Controls 6, `asInvoker`, `PerMonitorV2`); `go generate` writes both. The tooltip is the state and the reason, cut to 127 characters.

The tray asks for `glance` every 5 seconds, at once after a pause, a resume or Connect this PC, and when the menu opens. While the service does not run it asks less often, up to once a minute. One tray runs in each session: a mutex `Local\HTC Fleet tray`; a second start from the Start menu shows the first one's menu and ends. The tray registers with `RegisterApplicationRestart` and ends on `WM_ENDSESSION`, so that an upgrade's Restart Manager can close it and start it again.

At sign-in Windows starts it with `-signin` from the Run key. A person who turns Open at sign-in off gets `OpenAtSignIn` = 0, a `REG_DWORD` in `HKCU\Software\HTC Fleet\Tray`; started with `-signin`, the tray then ends at once. Turning it on deletes the value. Started from the Start menu, without `-signin`, it runs either way. Uninstalling leaves that value in each profile.

### The pipe

Each time it starts, the service makes its pipe under a new random name, `\\.\pipe\htc-wsl-` and 32 hexadecimal digits, as the first instance, owned by SYSTEM; if another process has made that name, it takes another. It writes the name to the value `Pipe` of `HKEY_LOCAL_MACHINE\SOFTWARE\HTC Fleet\Service`, a key that Administrators own and only SYSTEM and Administrators may change, removes the value when it stops, and the uninstall removes the key. Clients read the name there. Clients connect for identification only (`SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION`); the service knows each client by the token of the connection, which it reads after the client's first message, on a thread that takes on the client's identity only for that and gives it up at once: the session, the account and its SID, whether it is LocalSystem, whether Administrators is among its enabled groups, and whether the session is the active console session. The commands and the session helpers send nothing until they have checked the pipe's owner is SYSTEM and, where Windows lets them look at the server's process, that it runs as SYSTEM from the service's `htc-wsl.exe`. Only SYSTEM, or a process with the privilege to restore files, can give an object to another account ([privilege constants](https://learn.microsoft.com/en-us/windows/win32/secauthz/privilege-constants)).

## Logs

`htc-wsl` logs to `C:\ProgramData\htc-fleet\log\htc-wsl.log`, which starts again at 8 MB, the previous one kept as `htc-wsl.log.old`. Through the link every line of it, from any part of the service, also goes to `/run/htc-wsl/log`. The last 200 written while the link was down, or that a link did not read, follow once it runs again; logging never waits for the link. A line longer than 8 KiB goes through the link cut, with how many bytes were left out. The distribution's own lines from the link go into `htc-wsl.log` only.

## What the other parts need

- The variants `chtc-wsl` and `chtc-wsl-vpn` (in `linux/release/variants`) have `HTC_EP_SHARE_GPU`; `chtc-wsl-nogpu` is `chtc-wsl` without the GPU, for a PC whose `ZYGOTE_ALLOW_GPUS` is `False`; `watch`, `firewall`, `guard` and `owner-probe` read `/run/htc-wsl`; `ep.wsl.conf` sizes `RESERVED_MEMORY` and the `*FreeMemory` settings to the virtual machine.
- htc-zygote reports `Host = wsl`, and the serial number, model, host name, Windows build and reporting key of `/run/htc-wsl/machine`; it sends `/run/htc-wsl/log` as the log of `windows`.
- fleetd serves `install.ps1` with the release's MSI, offers a Windows PC only releases for Windows PCs and `FLEET_DEFAULT_PROFILE_WSL` as its first profile, takes distress reports, and shows the reports and the Windows build on the machine's page.

## Facts and guesses

From Microsoft's documentation:

- `.wslconfig` is read from `%UserProfile%` of the user who runs WSL. `memory`, `processors`, `swap`, `localhostForwarding`, `guiApplications`, `defaultVhdSize`, `gpuSupport` are `[wsl2]` settings; `instanceIdleTimeout` is a `[general]` setting whose value `-1` disables shutdown when idle; `vmIdleTimeout`, `networkingMode`, `firewall` and `nestedVirtualization` are Windows 11 only, the networking ones 22H2. `autoMemoryReclaim` defaults to `dropCache`. cgroups default to v2. [Advanced settings configuration in WSL](https://learn.microsoft.com/en-us/windows/wsl/wsl-config)
- With `[automount] enabled=false`, drives can still be mounted by hand or through `fstab`. `[boot]` is documented for Windows 11 and Server 2022. (same page)
- systemd services do not keep a WSL instance alive. [systemd](https://learn.microsoft.com/en-us/windows/wsl/systemd)
- In NAT mode the Windows host is the distribution's default gateway. [Networking](https://learn.microsoft.com/en-us/windows/wsl/networking)
- Hyper-V firewall rules and settings apply per VM creator, WSL's being `{40E0AC32-46A5-438A-A0B2-2B479E8F2E90}`, not per virtual machine. [Hyper-V firewall](https://learn.microsoft.com/en-us/windows/security/operating-system-security/network-security/windows-firewall/hyper-v-firewall), [New-NetFirewallHyperVRule](https://learn.microsoft.com/en-us/powershell/module/netsecurity/new-netfirewallhypervrule)
- Intune and group policy can disable WSL, custom networking configuration and `kernelCommandLine` in `.wslconfig`, and set the default networking mode. [Intune settings](https://learn.microsoft.com/en-us/windows/wsl/intune)
- `GetLastInputInfo` reports only the session that calls it. [GetLastInputInfo](https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-getlastinputinfo)
- A service learns of a logon only if it was running before it. [HandlerEx](https://learn.microsoft.com/en-us/windows/win32/api/winsvc/nc-winsvc-lphandler_function_ex)
- `WTSINFOEX_LEVEL1` gives a session's lock state. [WTSINFOEX_LEVEL1_W](https://learn.microsoft.com/en-us/windows/win32/api/wtsapi32/ns-wtsapi32-wtsinfoex_level1_w)
- `WslConfigureDistribution` sets a distribution's default user and flags. [WslConfigureDistribution](https://learn.microsoft.com/en-us/windows/win32/api/wslapi/nf-wslapi-wslconfiguredistribution)

From the WSL kernel's [`config-wsl`](https://github.com/microsoft/WSL2-Linux-Kernel/blob/linux-msft-wsl-6.6.y/arch/x86/configs/config-wsl), 6.6 and 6.18: nftables with the `inet` family, conntrack, `fib` and `ct` (modules), bridges, `veth`, TUN, FUSE and overlayfs are there. `CONFIG_LSM` lists SELinux before AppArmor, so AppArmor is most likely not active (guess); htc-zygote then starts components without their AppArmor profiles.

From GitHub's runner images: `windows-2025` (Windows Server 2025, build 26100) has WSL 2 installed (3.0.5 in image 20261213); its [build script](https://github.com/actions/runner-images/blob/main/images/windows/scripts/build/Install-WSL2.ps1) runs `wsl.exe --install --no-distribution`. Jobs there that start WSL 2 virtual machines freeze about 1% of the time ([actions/runner-images#14938](https://github.com/actions/runner-images/issues/14938)).

## Not yet known

To find out on a Windows 11 PC, in this order:

1. Whether `wsl.exe` works for an account that is not signed in, started from a LocalSystem service with `LogonUser` and the token's environment (CI covers this on Windows Server).
2. Whether each Windows account gets a virtual machine of its own, so that waiting for the idle machine to stop, or `wsl --shutdown` as `htc-fleet`, leaves the owner's own WSL alone.
3. Whether an attached `wsl.exe` keeps the distribution up for days.
4. Whether WSL 2 honors the registration's interop and drive flags on the Windows side.
5. Whether `defaultVhdSize` applies to `wsl --import`.
6. How long a new VPN's routes are reachable before `guard` blocks them.
7. Whether `GetLastInputInfo` in a locked session sees input at the lock screen.
8. Whether `vmwp.exe` and `vmmemWSL` of htc-fleet's machine run as its virtual account, and whether that account is on `ext4.vhdx` while it runs (WSL's source says so; Windows' behaviour is not documented): the log says when the machine's processes are not found, and `htc-wsl status` gives it as the GPU's reason.
9. Whether the helper starts in a signed-in session from session 0 on `winsta0\default`.
10. On a PC with an NVIDIA GPU, everything in [The GPU](#the-gpu): `/usr/lib/wsl` in htc-zygote's namespace, `--gpus` in Docker, `condor_gpu_discovery`, CUDA and Apptainer in a job, with nobody signed in.
11. On that PC, the owner's use of the GPU:
    - `typeperf "\GPU Engine(*)\Utilization Percentage" "\GPU Process Memory(*)\Local Usage" -si 2 -sc 300 -f CSV`, run as SYSTEM (`psexec -s`): that the counters exist for a service, and their instance names. Record an idle desktop, a locked one, a video, a game, a CUDA job in htc-fleet's distribution and one in the owner's own WSL or Docker Desktop, as fixtures for `MeasureGPU`.
    - With a CUDA job running: `htc-wsl status` shows the jobs' load and memory and the owner's near 0. If the owner's load rises with the job's, the work is charged to a process that `FindVM` does not count as ours; find which (`vmmemWSL` or `vmwp.exe`).
    - The same CUDA job in the owner's own WSL counts as the owner's.
    - A game, windowed and full screen (borderless and exclusive): heavy within 4 seconds, `OwnerFullScreen` for full screen, and the job vacated; the log's line when heavy use starts.
    - A video in a browser: `OwnerGPUVideoLoad` rises and the owner's load stays below 25%.
    - Calibrate the thresholds from the fixtures, and the memory of `dwm.exe` and of browsers.
    - The self-test with the NVIDIA container toolkit removed: CPU jobs run, and `GpuJobsReason` says why the GPU was dropped.
12. A test job, as `macmini/probe`, that tries interop, DrvFs, the LAN and the host from root in the distribution.

## Tests

| | Where | Covers |
|---|---|---|
| `go test ./windows/... ./installer/` | any machine | settings, the files `htc-wsl` writes, the report format, the owner, finding htc-fleet's machine among the owner's, the GPU's counters and when the owner uses it, Windows' routes, the link, the service against the real link over pipes (restarts, commands, distress, glances shared among clients), the link's upgrade script run with `sh` on a directory of the test's own, `install.ps1`'s filling in, the setup program's address check, wait and address of the code |
| `go test ./linux/...` | any machine | `watch`, `firewall`, `guard`, `owner-probe`, `self-test` and `htc-ep-release` with `/run/htc-wsl` |
| `go test ./windows/tray/ ./windows/cmd/htc-fleet-tray/ ./internal/glance/` | any machine | the tray's menu, icon and tooltip for each answer, which machine pages it opens, the icons' pixels and their resources, the sizes of the Windows structures it passes |
| `GOOS=windows` vet and golangci-lint | any machine | that the Windows code builds and lints |
| `.github/workflows/windows.yml` | `windows-2025` | the Go tests on Windows, `winsvc`'s calls into Windows among them; `make windows`; the MSI; `irm .../install.ps1 \| iex` from a local server with WSL already there; the service importing the distribution and starting `wsl.exe` as `htc-fleet`; the link's reports; htc-zygote installed in the distribution, running, with the service's address; `htc-wsl enroll` started and stopped twice; restarting the service; uninstalling, and that nothing stays. The setup program, in a job beside it: an http address refused before anything is installed; `/quiet` with `SERVICE`; the settings with that address and the build's keys; one entry in Settings, Apps; `htc-wsl connect` waiting and asking the service; uninstalling with `/uninstall`, and that nothing stays. The upgrade, in a third job: the newest published setup program, then this build as the release after it and as the one after that, each keeping one HTC Fleet in Settings, Apps, the service running and answering, `htc-fleet`, `00-install.conf`, `HKLM\SOFTWARE\HTC Fleet` and the distribution, with no trace of `htc-wsl unregister` or `remove`; then the older build leaving the newer one installed |
| `e2e/wsl`, in `.github/workflows/windows.yml` | `windows-2025`, on `main` and on pull requests that touch the Windows side | the MSI installed with the address of a test htc-fleetd, which runs in a WSL distribution of the test's own; `AUTH_SSL_CLIENT_CAFILE` naming the test's certificate authority, and refused while `Users` may change its file; enrolling with `htc-wsl enroll` and the device flow; the latest published `chtc-wsl`, signed with the CI key, assigned by a profile; and, from the service, every component running, the machine's state, its Windows build, host name and pool token, and each field that the machine page's test (`web/src/testdata/machines/wsl.json`) has |

CI does not cover: installing WSL where it is missing and the restart, by either installer (a hosted runner cannot restart within a job); the setup program's window, its message boxes, the window of `htc-wsl connect -window` and the browser that it opens; the tray icon, its menu and starting at sign-in; Windows 11 itself; signed-in users, input, locking and Remote Desktop; sleep and battery; a pool, and jobs; distress reports reaching fleetd (they wait 15 minutes).
