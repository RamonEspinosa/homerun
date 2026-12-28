# The first run on the Raspberry Pi

About 10 minutes, at a moment when nobody at home needs the network.

## If the home network misbehaves

This takes everything back. It needs no internet and no DNS, and can be repeated:

```sh
sudo ~/.local/bin/homerun system remove && echo REMOVED
```

If it does not say `REMOVED`:

```sh
sudo systemctl disable homerun.service homerun-root.socket homerun-net.service; sudo reboot
```

No firewall rule of ours survives a restart by itself.

## 1. Set up

Follow the [quick start](../README.md#quick-start), in a terminal on the Pi:

```sh
curl -fsSL https://homerunci.netlify.app/install.sh | sh
```

Press Enter when it offers to set up. It asks for a GitHub token (it shows a link that creates the right one), for the repos to serve, and once for your sudo password. Everything else runs by itself: Firecracker, the network block, a test in a VM, and the boot service.

The last lines say one of two things:

- **`PASS`**: jobs cannot reach this Pi, the home network or Tailscale, and a small job of our own worked in a VM. It did not come from GitHub, so the first real job is still a test.
- **`FAIL`**: the reason is above it, marked ✗. Setup has taken its changes to the system back, unless it says otherwise. Copy the output.

To see every change first, without making any: `~/.local/bin/homerun setup --dry-run | less`, after the installation.

## 2. Look at the home

Open a website on your phone, and whatever else this Pi serves at home. Open a new ssh or remote desktop connection to the Pi. If something is worse than before, use the command at the top.

That is all. Jobs come only from workflows that ask for this machine; setup prints the line for that.

## Later, when it suits everyone

Restart the Pi with `sudo reboot`, repeat step 2, and run `~/.local/bin/homerun test`.

Two more tests are only in the repo. Get it, unless you have it:

```sh
cd ~ && git clone https://github.com/RamonEspinosa/homerun && cd homerun
```

In that folder, the first one shows that the test notices a missing block. For about a minute, the block is off for VMs that run only our own scripts. The last line should be `DRILL PASSED, for IPv4 and IPv6`; it says so if this machine has no IPv6 to test with.

```sh
sudo test/drill.sh "$HOME/.local/bin/homerun"
```

To show that the block holds when its parts are removed or killed while a VM runs, run this one, too. It asks first, takes about 10 minutes and leaves the rules of other programs alone. The last line should be `DRILL PASSED`.

```sh
sudo test/network-drill.sh "$HOME/.local/bin/homerun"
```

## What was tried

One Raspberry Pi with Debian 12 runs real jobs this way, also after a restart, beside Docker and Tailscale. The rules were tested against imitations of Docker, Tailscale and a home router, too. Other devices and systems were not tried.
