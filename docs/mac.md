# Mac support

> **Not tried on a real Mac yet.** Everything here was written from the sources of Tart, Softnet and GitHub's runner, and tested with a stand-in for Tart. Until [first-mac-run.md](first-mac-run.md) has been worked through, expect something to be wrong. `homerun` runs no job on a Mac before its network check has passed there.

## What a Mac does

| `runs-on` | Runs in | For |
|---|---|---|
| `ci-macos-arm64` | a macOS VM with Xcode | iOS, macOS and Android builds |
| `ci-linux-arm64` | an ARM Linux VM with Docker | everything else |

Each job gets a VM of its own, deleted afterwards. One line in a workflow chooses:

```yaml
runs-on: ci-macos-arm64
```

or, to switch between GitHub's runners and your own without editing the workflow:

```yaml
runs-on: ${{ vars.CI_RUNNER_MACOS || 'macos-latest' }}
```

[mac-jobs.md](mac-jobs.md) has an example for iOS and says what does not work.

You need a Mac with Apple silicon, macOS 26 or later and [Homebrew](https://brew.sh). Preparing the macOS image needs 163 GB of free disk; for Linux jobs alone, 28 GB are enough. Then run `homerun setup`. It installs Tart and Softnet, prepares the images, tests the network block and starts a service at each login.

## Why Tart, and not minitart

Checked on 24 December 2026, in the projects' own sources.

| | [Tart](https://github.com/openai/tart) 2.43.0 | [minitart](https://github.com/zurfyx/minitart) 0.1.52 |
|---|---|---|
| Is | a program that runs VMs | a whole runner manager on top of Tart |
| Licence | Fair Source (FSL-1.1, Apache 2.0 after two years) | MIT |
| Last release | 10 December 2026 | 22 December 2026, releases almost daily |
| Needs | macOS, and Softnet for the block | also Node 24 and a GitHub App of its own |

`homerun` drives **Tart directly**. minitart uses Tart too, so wrapping it would bring no better isolation. It has its own way to find jobs, sign in to GitHub, limit, update and show status, and each would compete with the one here, which Linux needs anyway. It also ends all VMs when it stops, while `homerun` lets jobs go on through an update.

What minitart's author measured on real Macs is used here: that VMs reach open ports of the Mac without extra rules, that macOS VMs need public DNS servers, and that `tart list` can disturb a VM that is starting.

Tart's licence allows any use except offering a product that competes with it. Running your own CI is fine. If `homerun` were ever sold as a service, read it again.

## How a job runs

1. `tart clone` copies the prepared image. The copy takes up only what the job changes.
2. `tart run` starts it, with the network block, and without shared folders, clipboard or screen.
3. The runner's single-use configuration goes through `tart exec -i` as standard input. It is in no argument, file or log on the Mac. In the VM it is in the environment of the runner, as on Linux. All VM files lie in a folder that only your user can open. That matters because whoever can open a VM's socket there can run commands in the VM.
4. When the job ends, the VM shuts itself down and is deleted. If it does not, it is stopped 90 seconds after GitHub reported the end.

A restart or update of `homerun` does not touch running jobs. After a restart of the Mac, what is left is deleted. So is the VM of a test that was killed, some minutes after its time is over.

**Limits.** All jobs share the Mac's CPU cores and its memory less 2 GB. A Linux job takes 2 cores and 3 GB, a macOS job 4 and 8 GB. At most two macOS VMs run at once: that is Apple's rule, and macOS enforces it. A steady stream of small Linux jobs can keep a macOS job waiting, because GitHub does not say that one waits. If that happens, lower `max_jobs`, or give macOS jobs less memory. `homerun test` and a new macOS image need one of the two places as well, and wait until one is free. While they have it, the service takes one macOS job fewer.

| Setting | Default | |
|---|---|---|
| `label`, `job_cpus`, `job_memory_mb` | `ci-linux-arm64`, 2, 3072 | Linux jobs |
| `macos_label`, `macos_cpus`, `macos_memory_mb` | `ci-macos-arm64`, 4, 8192 | macOS jobs |
| `macos_image` | `auto` | `off` for Linux jobs only, or a name such as `ghcr.io/cirruslabs/macos-tahoe-xcode:latest` |
| `linux_image` | `ghcr.io/cirruslabs/ubuntu:24.04` | |

After changing an image, run `homerun setup` again. Until the macOS image is there, only Linux jobs run, and `homerun status` says so.

## The network block

Every VM starts with Softnet, which stands between the VM and the Mac's network. The rules come from one place in the code, `networkArgs`:

- **Home network, Tailscale and other private ranges:** the same list as on Linux.
- **The Mac itself:** its address on the VM's network (`@host`), all ports. By default Softnet leaves that open, so a job could reach file sharing or AirPlay.
- **Networks that the Mac has a route to,** also with public addresses: a home or office network that uses such, or one behind a VPN. They are read from `netstat` just before a VM starts; if that fails, it does not start.
- **Your public address,** because routers often answer on it from inside, too.
- **IPv6:** Softnet drops everything but IPv4.

DNS therefore goes to 1.1.1.1 and 9.9.9.9, which the prepared images use.

Before any job, `homerun` starts a Linux VM with exactly these rules, tries all of it from inside, and also needs the internet to work. This is [the same check as on Linux](network-interface.md). If an address is reached, or something could not be tried, the gate stays closed and `homerun status` says why. That includes Softnet missing, too old, or without its rights, and a public address that cannot be found.

Differences from Linux:

- The check runs in a Linux VM. macOS VMs get the same rules, but the check does not run inside one.
- When the Mac moves to a network where it gets the same address and router, the check is not repeated. The networks of the Mac are read again for each new VM, and the public address is looked up again for each check, and for a new VM when the last look is over five minutes old.
- A running VM keeps the list it was started with. On Linux, a reload of the rules also reaches running VMs. So a VPN that connects during a job is not blocked for that job if it leads to public addresses. Private ranges always are.
- The check does not try the networks behind other routes. A VPN that takes all traffic with two routes for half of the internet each (`0/1` and `128.0/1`) blocks everything: the check then fails and no job runs.
- The number of connections per VM is not limited.

Softnet needs to start as root. `setup` gives the program that right with `sudo`, as its documentation describes; it drops the right once it runs. `brew upgrade` would take it away, so `setup` pins Softnet. To update it: `brew unpin softnet && brew upgrade softnet`, then `homerun setup`.

## After a restart: automatic login or FileVault

Job VMs run only while you are logged in on the Mac, because macOS keeps their keys in your login keychain. `setup` asks, or takes `--login automatic` or `--login manual`:

- **Automatic login:** jobs go on after a power cut without you. FileVault must be off. Whoever takes the Mac can then read everything on it.
- **Manual login:** FileVault can stay on. Jobs wait until you log in on the Mac's screen.

`setup` only notes the choice and says what to change. It never changes these settings itself. For a Mac that holds nothing but CI, automatic login is convenient; for one with your own files, keep FileVault.

It also tells you if the Mac goes to sleep or stays off after a power cut, with the commands to change that.

## Images

`setup` downloads an image, starts it behind the block, sets DNS, installs the current GitHub runner (checked against GitHub's checksum), and for Linux also Docker and common tools. Jobs start from the result.

**Once a month, run `homerun setup --refresh-images`.** GitHub stops giving jobs to a runner 63 days after a newer one came out. `homerun status` tells you when it is time. A new macOS image is a download of about 70 GB.

The images come from Cirrus Labs, who also made Tart. They are third-party software: jobs run in them, with your repo's secrets.

## Next steps

- **Caches.** A job on a Mac starts from the image every time, so Docker layers and packages are downloaded again, and there is no `cache` setting; `actions/cache` works. The Linux cache disk could become a second disk (`tart run --disk`) for Linux VMs. macOS jobs need another way, because Xcode's caches are spread over the home folder.
- **A VM that waits**, to save the time it takes to start. `prestart` does nothing on a Mac yet.

## Removing it

`homerun uninstall` deletes the VMs, images and the service. It leaves Tart and Softnet, which you may use yourself: `brew uninstall tart softnet`.
