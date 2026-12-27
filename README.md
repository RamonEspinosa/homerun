<p align="center"><img src="docs/logo/homerun.svg" alt="" height="110"></p>

<h1 align="center">homerun</h1>

<p align="center"><a href="https://homerunci.netlify.app">homerunci.netlify.app</a></p>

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

For Ubuntu or Debian. [Details](docs/guide.md#set-up)

```sh
curl -fsSL https://homerunci.netlify.app/install.sh | sh
```

It installs `homerun` and offers to set it up, which should end with `PASS`. To set up later, or again, open a new terminal:

```sh
homerun setup
```

You can also [build it from source](docs/guide.md#build-it-from-source).

## Use it

In each job, change one line:

```yaml
runs-on: ${{ vars.CI_RUNNER || 'ubuntu-latest' }}
```

Then set the [Actions variable](docs/guide.md#move-a-project) `CI_RUNNER` to `ci-linux-x64`, or `ci-linux-arm64` on ARM; `homerun setup` ends with the commands for that. To go back, delete it. While your machine is off, jobs wait, and fail after 24 hours.

Android, Windows, deploying at home: [what works and what doesn't](docs/guide.md#what-works).

## Safety

- Jobs are kept from your files and home network, with [known gaps](docs/network-block.md#what-it-does-not-prevent). A serious bug in Linux or Firecracker could let one out.
- On Ubuntu, building the image yourself needs [a `sysctl` line](docs/guide.md#build-the-vm-image). It turns off an Ubuntu protection against kernel attacks until a restart.
- `homerun` installs its own signed updates. Trust its maintainer, or [turn them off](docs/guide.md#updates).

## State

Early. Tested on Linux (Intel/AMD and ARM), never on a Mac.

[Guide](docs/guide.md) · [Issues](https://github.com/RamonEspinosa/homerun/issues) · [Security reports](SECURITY.md)

[Apache License 2.0](LICENSE)
