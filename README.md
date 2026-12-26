# homerun

`homerun` turns your Linux machine into a runner for the GitHub Actions jobs of your repos.

> **New, and not security reviewed.** Use it only for private repos whose writers you trust. [What is safe, and what is not](#safety).

## Why

Private repos get [limited monthly Actions usage](https://docs.github.com/en/billing/concepts/product-billing/github-actions). CI-heavy projects use it up, then pay or stop.

[GitHub doesn't charge for jobs on your own machine](https://docs.github.com/en/actions/concepts/billing-and-usage). But GitHub's own runner brings security risks: by default, jobs run directly on your machine, leave things behind, and can reach your home network. That is why `homerun` exists.

## What you get

- A fresh virtual machine (VM) for every job, deleted afterwards.
- Cached packages and Docker layers, for faster later runs.

## Is it for you?

Yes, if:

- you run into your Actions limit, or pay for CI on private repos
- you have a Linux machine (Intel, AMD or ARM) that is mostly on and idle
- you don't want other people's code, or your own dependencies, running directly on it

If your repos are public, GitHub's standard runners are [free for you](https://docs.github.com/en/actions/concepts/billing-and-usage); use those. `homerun` is not advised for public repos, and serves them only if you allow it with `homerun repo add owner/repo --public`: strangers' code can then run on your machine, [inside a VM](docs/guide.md#public-repos).

## homerun or Fireactions?

[Fireactions](https://github.com/hostinger/fireactions) also runs each job in a throwaway Firecracker VM.

- **Take Fireactions** if your repos belong to an organization and you have a server with a spare disk for it, outside your home. It is the better choice there: Hostinger uses it in production, its VM images are ready to download, and it has Prometheus metrics.
- **Take `homerun`** if your repos belong to your personal account, which Fireactions does not support, or if the machine is in your home: `homerun` keeps jobs out of your home network, with [known gaps](docs/network-block.md#what-it-does-not-prevent), and needs no disk of its own. It can also serve an organization, but that is not tested.

[Compared point by point](docs/guide.md#homerun-or-fireactions), as of 26 December 2026.

## Quick start

For Ubuntu or Debian. What you do depends on the processor. `uname -m` shows which one you have:

| `uname -m` says | Your machine | Steps | Time |
|---|---|---|---|
| `x86_64` | Intel or AMD: most PCs and laptops | 1, 2, 4 | about 10 minutes |
| `aarch64` | ARM, such as a Raspberry Pi | 1, 2, 3, 4 | up to 1.5 hours, mostly waiting |

The difference is the *VM image*: the system that every job starts from. For Intel and AMD there is one to download. For ARM there is none yet, so your machine builds it, once.

### 1. Install tools

**Why:** `homerun` needs them to build itself and to keep jobs out of your network. **Skip it:** never; what you have already stays.

```sh
sudo apt update && sudo apt install -y git curl tar nftables iproute2 e2fsprogs python3 ca-certificates
```

### 2. Install `homerun`

**Why:** this builds the program from its source and puts it in `~/.local/bin`. It downloads Go for that if needed, about 800 MB on disk, and may add a line to your shell's profile so that new terminals find `homerun`. It needs no `sudo`. **Skip it:** never.

```sh
cd ~ && git clone https://github.com/RamonEspinosa/homerun && cd homerun
./install
```

It ends with the step that comes next on your machine.

### 3. Build the VM image, only on ARM

**Why:** there is no image to download for ARM. **Skip it** on Intel and AMD, or if `./install` said that an image is here already.

1. Let your user start virtual machines, which the build does:

   ```sh
   sudo usermod -aG kvm "$USER"
   ```

2. Restart the machine, because this counts only after a new login. Then check it. You should see `OK`:

   ```sh
   id -nG | grep -qw kvm && echo OK
   ```

3. Only on Ubuntu, not on Raspberry Pi OS or Debian: allow the build to make its sandbox, until the next restart ([what this turns off](#safety)).

   ```sh
   sudo sysctl kernel.apparmor_restrict_unprivileged_userns=0
   ```

4. Build and test the image. This takes up to an hour and needs 7 GB of free disk. Over SSH, start `tmux` first, so that a lost connection does not stop it.

   ```sh
   cd ~/homerun && image/build.sh && image/test/run.sh
   ```

   You should see `THE IMAGE PASSED`. You do not have to repeat this for updates; a new image [about once a year](docs/guide.md#the-vm-image) is a good idea.

### 4. Set up

**Why:** this connects the machine to GitHub, blocks jobs from your network, tests that in a VM, and starts `homerun` with the machine. On Intel and AMD it first downloads the VM image, about 500 MB. **Skip it:** never.

```sh
~/.local/bin/homerun setup
```

It asks for a GitHub token, with a link that creates the right one, for the repos to serve, and for your `sudo` password. It should end with `PASS`. If not, it says why; fix that and run it again, and it continues where it stopped.

More about each step is [in the guide](docs/guide.md#set-up).

## Use it

In each job, change one line:

```yaml
runs-on: ${{ vars.CI_RUNNER || 'ubuntu-latest' }}
```

Then set the [Actions variable](docs/guide.md#move-a-project) `CI_RUNNER` to `ci-linux-x64`, or `ci-linux-arm64` on ARM; `homerun setup` ends with the commands for that. To go back, delete it. While your machine is off, jobs wait, and fail after 24 hours.

Android, Windows, deploying at home: [what works and what doesn't](docs/guide.md#what-works).

## Safety

- Jobs are kept from your files and home network, with [known gaps](docs/network-block.md#what-it-does-not-prevent). A serious bug in Linux or Firecracker could let one out.
- The `sysctl` line in step 3, only for building the image yourself, turns off an Ubuntu protection against kernel attacks until a restart.
- `homerun` installs its own signed updates. Trust its maintainer, or [turn them off](docs/guide.md#updates).

## State

Early. Tested on Linux (Intel/AMD and ARM), never on a Mac.

[Guide](docs/guide.md) · [Issues](https://github.com/RamonEspinosa/homerun/issues) · [Security reports](SECURITY.md)

[Apache License 2.0](LICENSE)
