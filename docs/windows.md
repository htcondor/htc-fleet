# Windows PCs

A Windows PC lends itself to HTCondor while nobody uses it. Jobs run in a WSL 2
distribution of its own, `htc-fleet`, and leave when somebody comes back.

## Install

This needs Windows 11, version 22H2 or later, x64, with virtualization on in
the firmware ([how](https://aka.ms/enablevirtualization)).

Download the setup program, `htc-fleet-setup-VERSION-x64.exe`, from the
fleet's Add a machine page, which shows the fleet's address too; each release
of htc-fleet has it as well. Paste or type the fleet's address, such as
`https://fleet.example.org` or `fleet.example.org`, and click Next: setup
shows the address it will use, or says what is wrong with it. Click Install,
and Windows asks for an administrator. Setup installs WSL if it is missing, or if it is
installed only for you from the Microsoft Store, and turns on Virtual Machine
Platform; if Windows must restart, setup carries on after you sign in again.
At the end, click Connect this PC: a window waits for the PC to be ready, then
opens the fleet's page in your browser. Sign in there and check that it shows
the same code as the window. The window's Open the fleet's page opens it
again, and it shows the address to open on another device. To upgrade, run a
newer setup program and click Install: the PC keeps its fleet.

Or, in PowerShell, run as administrator:

```
irm https://fleet.example.org/install.ps1 | iex
```

The Add a machine page shows the line with its own address, under Use
PowerShell instead. The script does
what setup does, then shows an address and a code: open the address on any
device, sign in, and check that the code and the PC are yours. Run the same
line again to upgrade.

Everything runs under one local account, `htc-fleet`, which cannot sign in.

If the distribution does not start, the window or the script says why, prints
what to send for help, and stops. `htc-wsl status` says the same.

## When the PC is lent

Jobs start once nobody has used the PC for the profile's `StartIdleTime`, 15
minutes unless the service sets otherwise, and leave when somebody does. These
settings change that:

| Setting | Default | |
|---|---|---|
| `ZYGOTE_WSL_WHILE_LOGGED_IN` | `True` | `False`: lend the PC only while nobody is signed in |
| `ZYGOTE_WSL_ON_BATTERY` | `False` | Lend the PC on battery power |
| `ZYGOTE_WSL_KEEP_AWAKE` | `True` | Keep the PC awake while a job runs |
| `ZYGOTE_WSL_MEMORY_MB` | half the PC's memory | Memory for jobs |
| `ZYGOTE_WSL_PROCESSORS` | all | Processors for jobs |
| `ZYGOTE_WSL_GPU` | `True` | `False`: jobs never get the GPU, whatever the PC's page says |

A PC that sleeps takes no jobs; its power plan sets when it sleeps.

No job starts while Windows counts the network as metered: a connection set as
metered, a cellular data plan, roaming, or a data limit that is near or reached.
Jobs that are running finish.

Settings are lines `NAME = value` in a file in `C:\ProgramData\htc-fleet\config.d`,
such as `50-site.conf`, which only administrators may change. The rest are in
[the design](../windows/docs/DESIGN.md#settings).

With `HTC_EP_LENDING_HOURS` from the profile or the PC's page in the service,
jobs run only in those hours of the week, in Windows' time zone.

With `HTC_EP_SHARE_GPU = true`, likewise, jobs may use the PC's NVIDIA GPU;
jobs that need no GPU run beside them. A job with the GPU starts only once
nobody has used the GPU on Windows for `StartIdleTime`, and leaves within
half a minute when somebody does. Using the GPU means a program full screen, a
GPU engine busy (25% for 4 seconds, or 10% over a minute), or 1 GB of the
GPU's memory, or 15% of it if more. Watching a video does not count. When Windows
cannot tell, no job uses the GPU. A PC with two NVIDIA GPUs lends neither.
The GPU needs NVIDIA's driver for Windows. `htc-wsl status` shows what
Windows sees of the GPU.

## The icon

HTC Fleet's icon in the notification area, by the clock, shows how the PC
stands. Windows starts it when you sign in; at first it is among the hidden
icons under the arrow. To keep it by the clock, drag it there, or turn it on
in Settings, Personalization, Taskbar, Other system tray icons. The Start
menu's HTC Fleet starts it again after you quit it.
Its badge says:

| Badge | |
|---|---|
| Check | Lending: the PC takes jobs while nobody uses it |
| Pause | Paused: no jobs start until somebody resumes |
| Exclamation mark | Not working: something stops the PC from lending; the menu says what |
| Clock | Waiting for the fleet's staff to approve the PC |
| Cross | Not connected to a fleet, or the service is not running |

Point at it to see the state and why. Click it for the menu:

| Item | |
|---|---|
| The first lines | The state, why, and what to do about it |
| Connect this PC… | Connect the PC to the fleet, as setup's Connect this PC; Windows asks for an administrator |
| Pause lending | Jobs leave, and no more start until you resume |
| Resume lending | Lend the PC again |
| Open machine page | The PC's page on the fleet, in your browser |
| Open at sign-in | Uncheck it and the icon no longer starts when you sign in |
| Quit HTC Fleet | Close the icon; the PC lends as before |

Pause lending and Resume lending show for whoever may pause and resume, as
below. The icon runs without administrator rights, so its pause is a pause
at the screen, even for an administrator. After `htc-wsl pause` as
administrator, the menu offers no Resume lending; `htc-wsl resume` as
administrator ends that pause.

## Commands

In a terminal:

| `htc-wsl ...` | |
|---|---|
| `status` | What the PC is doing, and its settings |
| `glance` | How the PC stands for you, as JSON |
| `pause` | Jobs leave, and no more start until you resume |
| `resume` | Lend the PC again |
| `logs` | The end of the log, which also reaches fleetd as the log `windows` |
| `connect` | Wait for the PC to be ready, then connect it to the fleet |
| `enroll` | Connect the PC, if the installer did not |
| `restart` | Restart the distribution and htc-zygote, without restarting Windows; running containers stop. While jobs run, or while it is not known whether they do, it asks for `-force` |

Anybody signed in may run `status` and `glance`. The person at the PC's
screen may run `pause` and `resume`, unless an administrator sets
`ZYGOTE_WSL_USERS_MAY_PAUSE = False`; then only administrators may pause and
resume. Over Remote Desktop, or in a session that is not at the screen, only
administrators may. Administrators may run all of them, and only they may
restart. A pause by an administrator stays until an administrator resumes;
a pause at the screen ends when whoever is at the screen resumes.

`htc-wsl restart -vm` also restarts WSL's virtual machine. It waits for WSL to
stop the idle machine, `ZYGOTE_WSL_VM_IDLE_TIMEOUT` and 15 seconds (75 seconds
by default), and cannot see whether it did. Once a restart has begun, it
completes even if you stop the command.

## Uninstall

Remove "HTC Fleet" in Settings, Apps, Installed apps, or run the setup
program with `/uninstall`, or `msiexec /x` with the package if you installed
that. This removes the distribution, the `htc-fleet` account and
`C:\ProgramData\htc-fleet`. If something cannot be removed, the uninstall
still ends, and `C:\ProgramData\htc-fleet\log\remove.log` and an error from
`htc-wsl` in the Application event log say what stays.

## For IT

The setup program installs silently, and removes HTC Fleet the same way:

```
htc-fleet-setup-1.2.3-x64.exe SERVICE=https://fleet.example.org /quiet /norestart /log setup.log
htc-fleet-setup-1.2.3-x64.exe /uninstall /quiet
```

It exits with 3010 when Windows must restart for WSL, and carries on after
the restart, once an administrator signs in. For Intune or Configuration
Manager, the package inside it installs silently too, once WSL is there. The
Add a machine page shows both command lines, with the fleet's address and
keys, under For IT:

```
msiexec /i htc-fleet-wsl-1.2.3-x64.msi /qn FLEETD_URL=https://fleet.example.org FLEET_RELEASE_KEYS=ml-dsa-87:...
```

`htc-wsl key` prints the PC's key for the service's
[lists of known machines](fleetd.md#lists-of-known-machines). Settings files
in `config.d` can come from Intune or Configuration Manager. With
`ZYGOTE_WSL_SELF_UPDATE = False`, the default, IT's tools upgrade the package.

A service whose certificate does not chain to an authority that Windows
trusts needs `AUTH_SSL_CLIENT_CAFILE` in a file of `config.d`: the absolute
path of a file of certificate authorities, in PEM, such as
`C:\ProgramData\htc-fleet\ca.pem`. Like the settings, only SYSTEM and the
administrators may own or change that file; otherwise `htc-wsl` refuses the
settings, and `htc-wsl logs` says why.

### WSL

`htc-fleet` needs WSL installed for every account, as WSL's MSI does
(`C:\Program Files\WSL`). WSL from the Microsoft Store is installed only for
the people who installed it, and then `htc-wsl status` says so: install the
x64 `.msi` from [WSL's releases](https://github.com/microsoft/WSL/releases),
or deploy it with your tools, and run the installer again.

If your organisation's policy turns WSL off (`AllowWSL` in
`HKLM\SOFTWARE\Policies\WSL`, from Intune or Group Policy), `htc-wsl status`
says so; HTC Fleet needs it allowed on the PC. With `AllowInboxWSL` off, WSL
must be installed for every account.

`htc-wsl status` also says when `htc-fleet` cannot read
`C:\Program Files\htc-fleet` or write in `C:\ProgramData\htc-fleet\wsl`,
when that directory has another account's files, when virtualization is off,
and when Windows Security's controlled folder access may have blocked WSL.
