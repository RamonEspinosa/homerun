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

For Ubuntu or Debian, [explained in the guide](docs/guide.md#set-up).

1. Install tools:

   ```sh
   sudo apt update && sudo apt install -y git curl tar nftables iproute2 e2fsprogs python3 ca-certificates
   ```

2. Install `homerun`:

   ```sh
   git clone https://github.com/RamonEspinosa/homerun && cd homerun
   ./install
   ```

   It ends with the step that comes next for your machine.

3. **Only on ARM**, such as a Raspberry Pi: build the VM image, once. It takes up to an hour. On Intel and AMD, skip this; step 4 downloads the image, about 500 MB.

   Run this, then log out and in again:

   ```sh
   sudo usermod -aG kvm "$USER"
   ```

   On Ubuntu, also run `sudo sysctl kernel.apparmor_restrict_unprivileged_userns=0` ([why](#safety)). Then, in the folder `homerun`, and over SSH inside `tmux`, so that a lost connection does not stop it:

   ```sh
   image/build.sh && image/test/run.sh
   ```

4. Set up. It should say `PASS`:

   ```sh
   ~/.local/bin/homerun setup
   ```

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
