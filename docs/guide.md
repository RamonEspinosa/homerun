# Guide

The [README](../README.md) says what `homerun` is for and has the commands of the quick start. This page has the rest. Nobody but the maintainer has reported using it yet.

[Costs](#what-it-costs) · [Safety](#what-is-protected-and-what-is-not) · [Public repos](#public-repos) · [Speed](#how-fast-it-is) · [homerun or Fireactions](#homerun-or-fireactions) · [Set up](#set-up) · [Move a project](#move-a-project) · [Back to GitHub's runners](#go-back-to-githubs-runners) · [Daily use](#daily-use) · [The token](#the-token) · [Disk space](#disk-space) · [Updates](#updates) · [Uninstall](#uninstall) · [Problems](#if-something-is-wrong) · [More pages](#more-pages) · [Licences of the parts](#licences-of-the-parts)

## What it costs

The program is free. You need a machine, and some time once: if there is no ready [VM image](#the-vm-image) for its kind, most of it is the build of that. After that, a few minutes a year for [a new token](#the-token). GitHub announced a fee of $0.002 per minute for private jobs on your own machine in December 2025, and [put it off](https://github.blog/changelog/2025-12-16-coming-soon-simpler-pricing-and-a-better-experience-for-github-actions/); look there before you count on it.

## What is protected, and what is not

**Protected:** jobs are also kept away from your GitHub token and Tailscale. Before taking jobs, `homerun` checks in a VM that this machine, the router and Tailscale cannot be reached. If one can, it takes no job.

**Not protected:**

- A job can read the secrets that its workflow gets, as on GitHub.
- A job uses your internet connection, from your home address, and can use all of its speed.
- Whoever can push to the default branch can put something bad into that repo's cache. `homerun cache clear owner/repo` deletes it.
- Linux and Firecracker, which runs the VMs, can have bugs that let a job out. Serve only private repos whose writers you trust, and keep the machine updated. In a [public repo](#public-repos), anybody can send code.
- A new version of `homerun` that installs itself has your account on that machine, as with any program that updates itself. See [Updates](#updates).
- The GitHub token stays on the machine, readable only by you. It can change the settings of the repos in it, because GitHub has no narrower permission for the runners of a repo. For an organization there is one, which `homerun` then asks for; that is not tested.

[The network block](network-block.md) has the details.

## Public repos

**Not advised:** `homerun` is new and has had no security review. Use it only for private repos whose writers you trust.

Anyone can open a pull request against a public repo, so a stranger's code can run on your machine. It runs inside a VM, but the points above apply to it too, and GitHub [advises against](https://docs.github.com/en/actions/reference/security/secure-use#hardening-for-self-hosted-runners) self-hosted runners for public repos. GitHub's standard runners are free for them. If you serve one anyway, the safest is a machine that serves no private repos and holds nothing else. [All the risks, and what `homerun` does about them](network-block.md#public-repos).

If you still want it:

1. On GitHub, open the repo's **Settings > Actions > General**. Under **Approval for running fork pull request workflows from contributors**, choose **Require approval for all external contributors**. The default asks only for first-time contributors, and one accepted typo fix ends that. `homerun status` warns if another choice is set.
2. Read a pull request before you approve its run, also changes to the workflows. Workflows with `pull_request_target` [always run](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/approve-runs-from-forks), whatever this setting says.
3. Allow the repo. Without that, `homerun` refuses it, also if it was private before:

   ```sh
   homerun repo add owner/repo --public
   ```

Jobs of a public repo end after 6 hours, and those for pull requests get no cache. `--public=false` takes the permission back.

## How fast it is

Caches make later runs faster. How your machine compares with GitHub's depends on its processor and disk. Measured:

| Job | Without a cache | With a cache |
|---|---|---|
| Small web job (npm, Docker) on an x86 laptop | 81 s | 36 s |
| [Small Android build](android.md) on that laptop | 200 s | 68 s |
| Docker job on a Raspberry Pi with a USB drive; 222 s at GitHub | 471 s | 388 to 430 s |
| The same job on the Pi's SD card | 874 to 1032 s | 586 and 626 s |

The build of the VM image takes up to an hour on a Raspberry Pi. You need none if a ready one is published for your kind of machine. On the laptop it took 25 minutes.

## homerun or Fireactions

[Fireactions](https://github.com/hostinger/fireactions) also runs GitHub Actions jobs in throwaway Firecracker VMs. This compares `homerun` with the Fireactions docs and source of 26 December 2026 (v2.2.2). Look there for changes since.

| | homerun | Fireactions |
|---|---|---|
| Made for | A person with a spare Linux machine | An organization with [a Linux server](https://fireactions.io/latest/help/faq/), physical or a VM with nested virtualization |
| Repos of personal accounts | Yes | [No](https://fireactions.io/latest/user-guide/overview/#requirements) ([source](https://github.com/hostinger/fireactions/blob/v2.2.2/server/config.go#L46), [open request](https://github.com/hostinger/fireactions/issues/299)) |
| Organizations | Built, not tested | Yes |
| Storage | Normal disk space | [A dedicated block device](https://fireactions.io/latest/user-guide/installation/#prerequisites), which setup wipes |
| Home network | Blocked, and checked before taking jobs, with [known gaps](network-block.md#what-it-does-not-prevent) | No block in [the documented setup](https://fireactions.io/latest/user-guide/installation/#configure-cni-network) |
| Cache between jobs | Built in | [Not built in](https://fireactions.io/latest/); a [Docker registry mirror](https://fireactions.io/latest/tutorials/docker-registry-mirror/) can be added |
| VM image | [Ready to download](#the-vm-image) if the signed list has one for your kind of machine, or your own | [Ready to download](https://fireactions.io/latest/user-guide/images/), or your own |
| Monitoring | `homerun status` and `homerun jobs` | [Prometheus metrics](https://fireactions.io/latest/user-guide/metrics/), and [commands](https://fireactions.io/latest/reference/cli/) such as `fireactions ps` |
| Track record | New and early; no use reported beyond its maintainer | [Since 2023](https://github.com/hostinger/fireactions/commit/b9960186c7eb695fbb0a8c59f8194d8604e72ee4), [used in production](https://fireactions.io/latest/user-guide/overview/#is-it-ready-for-production) at Hostinger; its docs still call it early |

**Fireactions is the better choice** for an organization with a server and a disk to give it, above all if you want metrics or a tool with a longer record. **`homerun` is the better choice** for the repos of a personal account, or for a machine in your home network. For an organization's repos on a machine at home, weigh the two: `homerun` blocks the home network but is not tested with organizations, and with Fireactions you have to block it yourself.

## Set up

The command is in the [quick start](../README.md#quick-start). It does both steps below.

**You need** a 64-bit Linux machine with systemd and hardware virtualization, and a user with `sudo`.

| | |
|---|---|
| Tried | Ubuntu 24.04 (x86), Debian 12 on a Raspberry Pi with 4 cores and 8 GB memory |
| Should work, not tested | Ubuntu 26.04, Debian 13 |
| Comfortable | 4 cores, 16 GB memory, 60 GB of free disk |

A rented machine, other systems and worries about SSH: [install.md](install.md). Jobs write a lot, so on a Raspberry Pi think about [a USB drive](other-drive.md).

**Before you start,** `ls /dev/kvm` must show a file. If not, turn on virtualization in the BIOS (VT-x or SVM). Docker need not be installed: each VM has its own.

**1. Install.** The [script](install.sh) downloads the published program, about 23 MB, into `~/.local/bin`. It takes only what is on the list that the maintainer has [signed](signing.md), and the program [updates itself](#updates) later. Nothing checks the script itself: it is as safe as this repo, GitHub and Netlify, which serves it. To read it first, download it without `| sh`.

**2. Set up.** The script asks if it should go on with this. If not, run `homerun setup` in a new terminal; the one that you installed from may not find `homerun` yet. Setup asks for a GitHub token, with a link that creates the right one: pick only the repos that this machine should serve. Then it asks for the repos to serve and once for your `sudo` password. After `FAIL`, the reason is above it, and a first setup has taken its system changes back. Fix it and run `homerun setup` again; your answers are saved. `homerun setup --dry-run` shows every system change without making any. It also downloads the VM image, from which every job starts: about 500 MB, checked against the same list. The [list](../release/index.json) names the kinds of machines under `manifests`: `x86_64` is Intel and AMD, `arm64` is ARM. If yours is missing there, the script says so: [build the image](#build-the-vm-image) before this step.

### Build it from source

This builds what is in the folder, also your own changes. On the laptop it took 90 seconds, 175 MB of downloads and 820 MB of disk.

```sh
sudo apt update && sudo apt install -y git curl tar nftables iproute2 e2fsprogs python3 ca-certificates
cd ~ && git clone https://github.com/RamonEspinosa/homerun && cd homerun && ./install
```

Then set up as above. `./install` says if you have to build the VM image first.

### Build the VM image

Only if none is published for your kind of machine, or if you want your own: setup takes that unless a newer one is installed. You need the clone from [the step before](#build-it-from-source), up to an hour, and 7 GB of free disk.

1. Your user must be in the group `kvm`, which counts only after a new login. `id -nG` then shows `kvm`. Running jobs does not need the group.

   ```sh
   sudo usermod -aG kvm "$USER" && sudo reboot
   ```

2. On Ubuntu only:

   ```sh
   sudo sysctl kernel.apparmor_restrict_unprivileged_userns=0
   ```

   It switches off a protection: normal programs may then make "user namespaces", which sandboxes use, but also attacks on the kernel. Only the build and its test need that, not the jobs. To switch the protection on again at once, and not only at the next restart, run the same line with `=1`.

3. Build and test. Over SSH, do it inside `tmux`, so that a lost connection does not stop it. You should see `THE IMAGE PASSED` at the end.

   ```sh
   cd ~/homerun && image/build.sh && image/test/run.sh
   ```

## Move a project

1. In each job, change the line `runs-on` as [the README shows](../README.md#use-it). Use this one label, not a list with `self-hosted`.
2. The variable `CI_RUNNER` belongs on GitHub under the repo's **Settings > Secrets and variables > Actions > Variables**. Its value is the label that `homerun status` shows.
3. If a job has a `timeout-minutes`, give it more room at first. The first runs have no cache, and your machine may be slower than GitHub's.
4. Open a pull request and look at its jobs. After you merge it, the runs on the default branch fill the cache.

### What works

| Your job uses | Here |
|---|---|
| `services:`, `docker build`, Compose | Works; as a service, Redis, Postgres and MySQL were tried. Images from Docker Hub count towards [its limit](https://docs.docker.com/docker-hub/usage/pulls/) for your own internet address, see [Problems](#if-something-is-wrong) |
| Node, Python, Go, Java | Keep your `setup-*` steps. The `cache:` option was tried with `setup-node` and `setup-go`. Node 24 and Python 3 are there without them. Jobs run on Ubuntu 26.04, for which `setup-python` has only newer releases: ask for `3.13`, not for an old `3.13.2` |
| Browser tests with Playwright | Chromium, Firefox and WebKit work after `npx playwright install --with-deps chromium`, or `firefox` or `webkit`; no browser is preinstalled. The browser stays for the next run, but `--with-deps` installs its system packages again every time |
| Jobs with `container:` | Works, also with `services:` |
| Artifacts between jobs, a matrix | Works |
| `setup-buildx-action`, `build-push-action` | Building works, also for two platforms. Add `driver: docker` under the `with:` of `setup-buildx-action`, or no layers stay for the next run. Pushing to GitHub's registry works, after `docker/login-action` and with `packages: write` under the job's `permissions:`. Other registries are not tested |
| Reusable workflows | Works, from the same repo and from a public one, if you can tell it which runner to use. From another private repo is not tested |
| Android builds and unit tests | Intel and AMD (x86) machines only, with more memory: [android.md](android.md) |
| Other tools, such as cloud programs | Install them in a step. There are far fewer than on GitHub: git, gcc, `gh`, `jq`, `yq`, Docker and the usual basics |
| Images for the other processor | Works through emulation, but slowly |
| Android tests on a device | Experimental: Android 14 or 15 in a container, on Intel and AMD machines, without Google Play services. Google's emulator does not work. [How](android.md#tests-on-a-device) |
| Deploying to a device in your home network | Does not work: jobs cannot reach it |
| Windows, macOS | Leave the job on GitHub's runners |

The rows with `container:`, Playwright, `setup-node`, `setup-python`, `setup-go`, artifacts, matrix, Buildx and reusable workflows were tried on the x86 laptop, with 4 CPUs and 8 GB per job and with the default size of 2 CPUs and 3 GB. Postgres, MySQL, Firefox, WebKit, the push to a registry and the workflow from another repo were tried there with the default size only. All of them passed, so none needs more than the default, but these were small tests: a large project may need [more](#more-or-bigger-jobs). `setup-java` was tried only for [Android](android.md), with 4 CPUs and 8 GB. On a Raspberry Pi, all of these passed too, with 2 CPUs and 2 GB per job, except `setup-java`, which was not tried there. To try them on your machine, use [test/compat/compat.yml](../test/compat/compat.yml).

**On ARM machines**, programs that exist only for x86 do not run directly. `ubuntu-latest` has an x86 processor.

A job gets 2 CPUs and 3 GB of memory unless you [change that](#more-or-bigger-jobs), for all jobs or only for some.

**Caches need no setup.** Each job starts with what its last successful run left:

- **Stays:** npm, pnpm, pip, Gradle, Playwright browsers, `setup-*` tools, Docker images, and the layers of `docker build` and Compose.
- **Does not stay:** containers, volumes, the workspace, and Go's modules. So keep the `cache:` option of `setup-go`, which is on by default.
- **Who changes a cache:** only a successful job on the default branch, after a push, a schedule or a manual start. Pull requests read it, and what they change is thrown away.
- **Jobs inside reusable workflows** never save one. They start with the repo's most recently used cache, if there is one.

## Go back to GitHub's runners

Without the variable `CI_RUNNER`, new runs use GitHub's runners, and your plan's included usage. To come back, add it again.

**If the machine is off, jobs do not move by themselves.** They wait, and fail after 24 hours. These steps need only GitHub's own tool [`gh`](https://cli.github.com), on any computer where you are logged in with it (`gh auth login`), so they also work when the machine cannot be reached.

**1. Switch the repo.** Put your repo in place of `owner/repo`. If you chose another label or have several sizes, first note what is set, because you need it for the way back:

```sh
gh variable list -R owner/repo
```

Then:

```sh
# New runs use GitHub's runners
gh variable delete CI_RUNNER -R owner/repo

# New runs use the machine again (ci-linux-arm64 on ARM)
gh variable set CI_RUNNER --body ci-linux-x64 -R owner/repo
```

A [size of its own](#a-size-of-its-own-for-some-jobs) has its own variable, so switch that, too. For the size `large`:

```sh
gh variable delete CI_RUNNER_LARGE -R owner/repo

# The machine again (ci-linux-arm64-large on ARM)
gh variable set CI_RUNNER_LARGE --body ci-linux-x64-large -R owner/repo
```

**For several repos**, list them once. If a variable is not there, `gh` says so and the loop goes on:

```sh
# All to GitHub's runners
for repo in owner/one owner/two owner/three; do
  for name in CI_RUNNER CI_RUNNER_LARGE; do
    gh variable delete "$name" -R "$repo"
  done
done
```

To bring them all back, set the label in the first line: `ci-linux-x64`, or `ci-linux-arm64` on ARM. Leave out the line with `CI_RUNNER_LARGE` if you have no size `large`:

```sh
label=ci-linux-x64
for repo in owner/one owner/two owner/three; do
  gh variable set CI_RUNNER --body "$label" -R "$repo"
  gh variable set CI_RUNNER_LARGE --body "$label-large" -R "$repo"
done
```

**2. Cancel the runs that wait.** They keep the old label. A run in which other jobs have begun already can be listed as `in_progress`:

```sh
gh run list -R owner/repo --status queued --limit 100
gh run list -R owner/repo --status in_progress --limit 100
gh run cancel RUN_ID -R owner/repo
```

If a run does not end, add `--force` to the last line.

**3. Start them again.** A re-run picks up the changed variable. This was tried from the machine to GitHub's runners. The run must have ended first:

```sh
gh run rerun RUN_ID -R owner/repo            # all jobs
gh run rerun RUN_ID --failed -R owner/repo   # only those that were cancelled or failed
```

*Re-run* on GitHub's page does the same. For a new run instead:

- **After a push:** push again. `git commit --allow-empty -m "Run CI again"` makes a commit without changes, which does not start workflows that are limited to some `paths`.
- **For a pull request:** push to its branch, or close and reopen it. Reopening starts workflows that do not limit the `types` of `pull_request`.
- **With `workflow_dispatch` in the workflow:** `gh workflow run ci.yml -R owner/repo --ref BRANCH`.

### Get an alert when the machine is off

`homerun` can call a URL every 5 minutes while the machine can take jobs. A monitoring service that expects these pings alerts you when they stop: the machine is off or offline, the network check failed, the token has expired, or one of the repos has a problem. Long jobs and updates do not stop them. This is off until you set a URL.

With [Healthchecks.io](https://healthchecks.io), as an example; it has a free plan, and was not tried with `homerun`:

1. Create a check there. Set its period to 5 minutes and its grace time to 1 hour. A restart or an update then causes no alert, and you still have most of the 24 hours.
2. Choose where its alerts go, such as your email.
3. Copy the check's ping URL. On the machine, run this and paste it:

   ```sh
   homerun ping set
   ```

4. After a minute, `homerun status` says whether the last ping worked. Look at the check on Healthchecks.io, too: it must show the ping. That service also answers with a success if it does not know the URL.

To see an alert once, turn the machine off for longer than the grace time.

- **What is sent:** a plain `GET` request without names of repos or jobs. The service sees your internet address, and that the program is `homerun`.
- **The URL is a secret:** whoever has it can send pings, and hide that your machine is off. `homerun` stores it readable only by you, and shows it neither in `status` nor in the log.
- **A ping that fails** changes nothing for jobs. It is tried again after a minute.
- **To turn it off:** `homerun ping off`. Also pause or delete the check, or it alerts you. The same goes for a planned break and before you uninstall `homerun`.

Another service works if it accepts `GET` and answers with a success, without sending the request on to another URL.

## Daily use

| Command | Does |
|---|---|
| `homerun status` | Shows what the machine is doing, and most problems |
| `homerun jobs` | Lists the latest jobs: how long they waited and ran, their result, and whether they had a cache |
| `homerun repo add`, `remove`, `list` | Changes which repos it serves |
| `homerun login` | Renews or switches the GitHub credential |
| `homerun config` | Shows or changes settings |
| `homerun size` | Gives some jobs more CPU and memory than others |
| `homerun ping` | Turns [alerts for a machine that is off](#get-an-alert-when-the-machine-is-off) on or off |
| `homerun cache clear` | Deletes caches, for the repos named or with `--all` |
| `homerun test` | Checks again that jobs can run safely |
| `homerun update` | Installs the newest signed release now, which otherwise happens by itself |
| `homerun uninstall` | Removes `homerun` from this machine and from GitHub |

Changes apply within seconds and never interrupt running jobs. Every command explains itself with `--help`.

Below its list, `homerun jobs` estimates what the remembered jobs of private repos, at most 100, would cost on GitHub's standard runners, with each job rounded up to a full minute. It is not what you saved: your plan's included usage may have covered some of it, and GitHub's machines may be faster or slower than yours.

### Another repo

Edit the token on GitHub so that it includes the repo, run `homerun repo add owner/repo`, and set `CI_RUNNER` there. A token covers one owner and a machine keeps one credential, so a machine serves the repos of one person or organization. Organizations and GitHub Apps are built, but not tested.

### More or bigger jobs

All repos share the machine. With `max_jobs auto`, the number of jobs at once is what fits by CPU and memory, with 2 GB kept for the machine, but at least one. Bigger jobs then mean fewer at once. A number you set yourself is not checked against CPU or memory, unless some jobs have [a size of their own](#a-size-of-its-own-for-some-jobs). A single job cannot be larger than the machine. After a change of size, `config` shows how many jobs can run at once:

```sh
homerun config job_cpus 4
homerun config job_memory_mb 8192
homerun config max_jobs 1        # or auto
```

### A size of its own for some jobs

So that a small job does not take the room of an Android build, give the large ones another size, here with 4 CPUs and 8 GB:

```sh
homerun size set large 4 8192
homerun config max_jobs auto     # a number stays the most, also if more would fit
```

Then change the line of those jobs, and add the variable `CI_RUNNER_LARGE` with the usual label and `-large`, such as `ci-linux-x64-large`:

```yaml
runs-on: ${{ vars.CI_RUNNER_LARGE || 'ubuntu-latest' }}
```

- **Side by side:** jobs of all sizes run together as far as CPU and memory allow. One that is too large for that runs alone, and the others wait with it, so choose sizes that leave room.
- **Nobody waits for ever:** if jobs of one size keep the machine full while another size waits, `homerun` notices within about three minutes, and gives the next room to whoever waits and uses the least. This needs `Actions: read`, and does not work for organizations. Repos take turns when a place becomes free, also without sizes.
- **A few seconds later:** a job of another size starts after others, because the VM that waits for the next job has the usual size.
- **To take a size away,** first change `CI_RUNNER_LARGE`, or its jobs wait for nobody. Then `homerun size remove large`; its running jobs still finish. `homerun size` lists the sizes.

Two sizes were tried with 92 real jobs of one repo on the x86 laptop, and all passed. Several busy repos at once, and sizes on ARM machines, were tested only without real jobs.

## The token

**It has to be renewed each year, or no more jobs arrive.** This is the one thing that a machine cannot do for itself. The link in `setup` asks for a year, the longest that a token with an end can last there. `homerun status` warns two weeks before the end, and GitHub sends an email. If GitHub stops accepting the token, such as after you deleted it, `homerun status` says so within minutes. Then make a new one and run `homerun login`. It needs `Administration: read and write` and `Actions: read`, for the repos that you serve. Updates [need nothing more](updates.md#the-credential).

## Disk space

`homerun` keeps 3 GB free and deletes the least recently used caches first. All caches together take up to a tenth of the disk, at least 4 GB, and one job's at most two thirds of that, up to 20 GB; a larger one is not saved. To free more: `homerun cache clear --all`, and, once setup has said `PASS`, `rm -rf ~/.cache/homerun-build`. A later image build downloads it again.

## Updates

**The program** updates itself when no job runs, and only if the maintainer has [signed](signing.md) the new version. `homerun status` shows it, and `homerun config updates off` stops it. Details: [updates and recovery](updates.md).

### The VM image

**You get it once:** `homerun setup` downloads it if one is [published for your kind of machine](#set-up), and otherwise [you build it](#build-the-vm-image). The only part that goes bad is GitHub's runner: GitHub gives no jobs to one 63 days after a newer one came out, or sooner after a critical security update. `homerun` gets the newer one from GitHub by itself, tries it in a VM and then with one job at a time, and keeps the one before until a job has passed. If 3 in a row bring nothing, the one before takes over again. That needs internet, some free disk and memory, and now and then a moment without jobs. **If it does not work out for two weeks, `homerun status` says why; then there are some weeks left to act.** It also shows the version in use. [How that works, and what you trust](runner-updates.md).

**A new image about once a year is a good idea,** though jobs run without it. The other tools in it stay as old as the build: Ubuntu's packages, Docker, Node, `git`. Known holes in them stay open while jobs run. If a newer image is published, a machine takes it by itself, like a new version of the program; nobody promises when there is one. To build one yourself, in [a clone](#build-it-from-source):

```sh
git pull --ff-only && image/build.sh && image/test/run.sh && homerun setup
```

On Ubuntu, [the `sysctl` line](#build-the-vm-image) comes first. No signature protects what `git pull` brings, so look at the latest commits before that. It helps only if the maintainer has raised the versions in `image/versions.env`; you can change them there yourself.

**An image up to version 2026.12.24.1** cannot take another runner. If `homerun status` says that the image is over 45 days old, build one more.

## Uninstall

First delete `CI_RUNNER` in every repo, or their jobs wait for a machine that is gone. Then run `homerun uninstall`. While jobs run it refuses; `--force` ends them. Delete by hand what it leaves:

- `~/.cache/homerun-build`.
- The token on GitHub, under **Settings > Developer settings > Personal access tokens**. It works until you do; the uninstall ends with a link.
- The folder you cloned, if you did. **Look first:** it may hold work of your own.
- The `PATH` line "Added by homerun" in your shell's profile.
- What `./install` may have added if you built from source: `mise` in `~/.local/bin`, the Go that it downloaded, and the folders `~/go`, `~/.cache/go-build`, `~/.cache/mise`, `~/.local/share/mise` and `~/.local/state/mise`. If you use Go or mise for anything else, keep them.

## If something is wrong

Start with `homerun status`. `homerun test` checks everything again, and `journalctl -u homerun` is the log.

| You see | Do |
|---|---|
| The job waits, and all slots are in use | Wait, or [allow more jobs](#more-or-bigger-jobs) |
| The job waits, slots are free, and you have set [job sizes](#a-size-of-its-own-for-some-jobs) | It may wait for CPU or memory that other jobs use, whatever its size. Wait until some have ended |
| The job waits, slots are free, and that is not the reason | Compare the job's `runs-on` with the label in `homerun status`. They must be the same single label; `status` gives a hint about jobs that ask for more labels. If they are the same, cancel the run and re-run it: GitHub sometimes leaves a job behind |
| `status` says that the service has just started | Wait a few minutes. No job runs before the network block has passed its check |
| The job waits, and `status` shows another failure | Fix what it names, then run `homerun setup` |
| `not enough disk space` | [Free some](#disk-space) |
| GitHub lost the runner, or the job stops without a reason | `homerun status` names the last jobs that this machine ended early, and why, such as for memory or disk space. `homerun jobs` lists older ones. If neither names it, look in the log |
| Exit code 137 | Often memory. Give jobs more, such as `homerun config job_memory_mb 6144` |
| `toomanyrequests` | Docker Hub's limit: 100 pulls in 6 hours without an account, for everybody behind your internet address. Sign in with `docker/login-action` before the pull: a free account has 200 of its own. Images that the cache keeps are not downloaded again |
| `command not found`, only here | Install the tool in a step |
| No connection to a device at home, only here | Blocked on purpose |
| `exec format error` on an ARM machine | The program is for x86 only |
| Slow every time | `homerun jobs` shows how long jobs waited and ran, and if they had a cache. Look for `Cache:` in the job's log. The cache fills only after a success on the default branch, see [Move a project](#move-a-project) |
| Something odd after a power cut | [updates.md](updates.md#after-a-restart-or-a-power-cut) |

## More pages

**Using it:** [install](install.md) (rented machines, SSH, Fedora) · [first run on a Raspberry Pi](first-sudo-run.md) · [Android](android.md) · [USB drive for jobs](other-drive.md) · Mac, not tried: [overview](mac.md), [jobs](mac-jobs.md), [first run](first-mac-run.md)

**How it works:** [network block](network-block.md) · [updates and recovery](updates.md) · [signing releases](signing.md) · [VM image](../image/README.md) · [how a VM is started](vm-contract.md) · [what a network must block](network-interface.md)

**Changing the code:** `go test ./...` needs no network. `internal/livetest` checks the GitHub side against a private repo of yours, and needs workflows that are not in this repo; see its package comment. [Try real jobs without root](network-interface.md#trying-real-jobs-without-root) says how to run VMs without `setup`.

**Bugs and ideas** go to the [issues](https://github.com/RamonEspinosa/homerun/issues). Everybody can read them, so leave out tokens and names of private repos. **A security hole** goes to GitHub's private form instead: [SECURITY.md](../SECURITY.md).

## Licences of the parts

The licence of this project lets you use, change and pass on the code under its terms, and it comes without any warranty. Its copyright is with the homerun authors. The program also contains [parts of other projects](../release/THIRD-PARTY.txt), and the VM image [many more](../image/SOURCES.md), each under its own licence.
