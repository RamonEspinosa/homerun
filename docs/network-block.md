# The network block

Job VMs reach the public internet and nothing else. `homerun setup --dry-run` prints every change to the system in full, for this machine.
To set up a machine, follow the [README](../README.md#quick-start); [install.md](install.md) says more about SSH and rented machines.

## What runs as root

Setup asks for `sudo` once and installs:

| What | Where |
|---|---|
| Firecracker, its jailer and the root helper `homerun-root` | `/usr/local/lib/homerun` |
| `homerun-net.service` loads the firewall rules at boot | `/etc/systemd/system` |
| `homerun-watch.service` looks after these rules while VMs run | `/etc/systemd/system` |
| `homerun-root.socket` and `homerun-root@.service` | `/etc/systemd/system` |
| A folder per VM slot, and the jails | `/var/lib/homerun` |

The helper is `cmd/root` and `internal/network/root`, with the standard library only. No daemon waits as root for requests: systemd starts the helper for each one on `/run/homerun/root.sock`, which only the user who ran setup can open. There are three:

| Request | Takes |
|---|---|
| `start` | slot number, VM name, memory, lifetime, log size |
| `stop` | slot number |
| `public` | the home's public IPv4 address, to block it |

None takes a path or a command. All values are checked, and unknown fields are refused.

For each VM, the helper runs in a systemd unit of its own (`homerun-vm-N.service`) with limits on memory, processes and lifetime. The memory limit is the job's memory and 1 GB for disk buffers; from 256 MB on, the kernel slows the VM down and empties the buffers. If this machine runs short, the VM is killed first. It builds the VM's network, then starts Firecracker through the jailer: own user and group (1900000000 + N, no account), own PID, mount and network namespace, and a root folder that holds only this VM's files. That user has no access to the owner's account. All of it disappears with the unit.

The helper also ends a VM when less than 1 GB of disk is free, because VMs outlive the service, which normally ends jobs at 3 GB.

The rest of `homerun` has no root rights.

Setup tests the block in a VM before it installs the boot service. If anything fails or is interrupted during a first installation, it takes all of it back. A failed repair leaves the rules of before in place.

### What root trusts

`sudo homerun system install` runs a program from your home folder, and installs `homerun-root` from there without a checksum. So **whoever controls your account when you run setup, repair or uninstall gets root**. That is true for any program of your own that you run with sudo, and no check inside the program could change it.

Firecracker and jailer are different: root compares the bytes that it installs with checksums built into `homerun`.

Automatic updates never run any of this; [updates.md](updates.md#root) says what they change and what they leave.

Between those runs, root uses only its own copies. The account can then ask for no more than the three requests above. The image and the kernel stay yours; only the VM's own user, inside the jail, opens them.

`/var/lib/homerun` can be on a drive of its own; [other-drive.md](other-drive.md) says what root then trusts.

## The network

```
VM eth0 --- tap0 [namespace homerunN] out0 --- homerunN [machine] --- internet
```

The rules are in `internal/network/block`. They sit in the nftables table `inet homerun`, twice: on the machine, and in each VM's namespace. The second set also has this machine's own addresses, the networks it has a route to and the home's public address, as they were when the VM started.

**If another program removes the machine's rules,** such as `nft flush ruleset` or a restart of `nftables.service`, the second set still protects all of these. While a VM runs, `homerun-watch.service` looks every 2 seconds and loads the machine's rules again, which `journalctl -u homerun-watch` shows. There is one for the machine, outside the VMs' own limits, so a busy job does not slow it down. It ends by itself when there is nothing left to look after.

- **The rules cannot be loaded:** after three tries in a row, the VMs are ended. No VM starts until the rules are whole, and `homerun status` says that the network block is not in place. The watcher goes on trying, at least once a minute, and then jobs start again by themselves.
- **`nft` is slow or does not answer:** that is not taken for lost rules. Only if nobody could look for a minute, the VMs are ended.
- **The watcher dies:** systemd starts it again, and so does each VM. If that fails for a minute, the VMs are ended, and none starts.

A flush also removes Docker's rules, and only a restart of Docker brings those back.

- **Blocked:** every address of the machine; private, link-local, multicast and Tailscale ranges; Azure's address for its machines (168.63.129.16); every network the machine has a route to; the home's public address; other VMs; IPv6; any source address but the VM's own.
- **DNS** only to Cloudflare, Quad9 and Google.
- **Limits:** 4096 connections per VM, and 400 new ones per second after a burst of 4000.
- **ARP:** a VM that invents senders is not answered, and the kernel does not remember them. Its table is shared by the whole machine, and a full one would cut the machine off from its network. Root helpers from before v0.2.0 lack this; `homerun status` says so, and `homerun setup` replaces them. After that, no job gets a VM from before; one that already runs keeps the old settings until it ends.
- **Packet size:** connections of VMs are told how much the machine's network carries, for clouds and VPNs with less than 1500 bytes.
- **Order:** a VM's rules are loaded before its network device exists. If anything fails, the VM does not start.
- **The namespace itself** may not use the network, so a process that escapes from the VM into the jail has none.

## Docker, ufw, Tailscale

Their rules are never changed or flushed. One rule is added outside our table, because Docker and ufw drop forwarded traffic they do not know, and no other table can overrule that:

```
iptables -I DOCKER-USER 1 -m mark --mark 0x8000000/0x8000000 -j ACCEPT
```

`DOCKER-USER` is the chain Docker provides for this. The mark is set only by our own table, after all checks, so the rule lets nothing through without it. Without Docker but with ufw, the rule goes in `FORWARD`.

If packet forwarding was off, it is on only while a VM runs, together with rules that forward nothing new for others. After the last VM it is turned off again, also if that VM was killed. It stays on if Docker, or another program with a network bridge, came meanwhile: that one needs it, too. Then the watcher goes on, too. Uninstall turns it off with the same exception, and says so if it stays on.

**If this machine is a router,** such as for WireGuard or Tailscale without a bridge, set `net.ipv4.ip_forward=1` in a file in `/etc/sysctl.d` and restart it. It then counts as a machine that forwarded before, and nothing is changed. If a VPN only turns forwarding on while a VM runs, that ends with the last VM.

What the dry run does not list: Firecracker's download into your own folder, short-lived files in `/run`, and that `homerun` asks Amazon, or Cloudflare if that fails, over HTTPS for the home's public address, which it keeps in `/var/lib/homerun/public`.

With firewalld, or a VPN that takes all traffic, VMs may get no internet. The check then fails and no job runs.

## What it does not prevent

- A job can use all of the internet connection's bandwidth, and thousands of connections in the home router.
- A job can keep the processor busy with packets that are then dropped.
- A changed public address is noticed by each check, which always looks, and when a job's VM starts, but then only if the last look was 10 minutes ago. Until then a job could reach what the router offers on the new address, as anyone on the internet can.
- With two internet lines, only one public address is blocked at a time. A job could reach what the router offers on the other one, as anyone on the internet can.
- If the home network has public addresses and they change, a running job is not kept from the new ones until the next VM starts. Private ranges are always blocked. After any change to the firewall or the network, `sudo systemctl reload homerun-net.service` does that at once.
- If another program removes the machine's rules while a VM runs, up to about 2 seconds pass before they are back. Meanwhile a machine that did not forward packets before can forward some for its neighbours, and a job is kept only from the addresses that were known when its VM started.
- Root helpers from v0.2.0 and before do not look for removed rules, know fewer addresses in the second set, and leave forwarding on. `homerun status` says so, and `homerun setup` replaces them. If the machine has a network bridge, forwarding can then stay on, with the rules that keep others from using it, until the next restart of the machine.
- A process that escapes from the VM into the jail has no network and no other files, but can still attack the kernel of the machine, and fill the disk down to 1 GB.
- That includes `io_uring`, a part of the kernel with many past flaws. Where the kernel offers it, Firecracker uses it for the VM's disks (its `Async` engine), because otherwise a slow disk also stops the VM's network. Firecracker 1.19 calls that engine a developer preview, not yet for production. To do without, turn `io_uring` off for the whole machine: `sudo sysctl kernel.io_uring_disabled=2` (Linux 6.6 or later; put it in `/etc/sysctl.d` to keep it). New VMs then use the `Sync` engine, and a job that writes a lot to a slow disk can lose its network meanwhile. For a machine that serves public repos, that is worth considering.

## Public repos

`homerun` refuses a public repo unless you allow it: `homerun repo add owner/repo --public`. That is a real change of who you trust. In a private repo, only people with access send jobs. In a public one, anyone on GitHub can: a pull request brings its own code, and its own workflow file.

**The safest is a machine of its own:** one that serves no private repos, and holds nothing else.

- **The VM is all that holds that code.** A flaw in Firecracker or in Linux's KVM (on a Mac: in Tart or macOS) that lets a job out would be open to anybody, not only to people you trust. Keep the machine updated.
- **VMs share the processor.** Jobs that run at the same time use the same cores and caches. Research has shown again and again that a program can guess something of what another one does there, keys included, even from inside a VM. `homerun` does not keep cores apart. So a stranger's job could in theory spy on a private repo's job beside it.
- **It uses your internet connection.** What a job does comes from your address: attacks on others, spam, mining. It can also print that address in a log that everybody can read.
- **It can keep your machine busy.** Many pull requests can fill the queue, and each job may run for 6 hours.

What `homerun` does about it:

- **No cache for strangers.** In a public repo, only jobs for code that is in the repo already get one: a push, a schedule or a manual start. A pull request starts without, so it cannot read what earlier jobs left, such as private packages. As everywhere, only jobs on the default branch change a cache.
- **A place for the others.** A job of a public repo is ended after 6 hours, as on GitHub's own runners, also if you take the permission back meanwhile. If the machine serves private repos, too, the public ones together leave room for one job of the usual size. **With `max_jobs` 1 that is not possible:** a private job then waits until the stranger's has ended. One public job may also be so large that nothing fits beside it.
- **Few questions to GitHub.** Your token has 5000 requests an hour for all repos. `homerun` never lists the jobs of a public repo, so `status` cannot say that some were left behind, and a large job of such a repo does not get room kept for it. Public repos do not work with `dispatch=polling`.
- **Disk.** If the disk is nearly full, a public repo's job that wrote more than 1 GB is ended before any other job. Before that, caches go, also those of private repos: a stranger can make their next jobs slower.
- **One repo at a time.** Only the repo that you name is allowed, never a whole organization, nor another repo that gets its name. A private repo that becomes public is refused until you allow it, and its waiting runners go at once. If an allowed repo becomes private, `homerun` notices within about 15 minutes, and the permission ends: public again, it needs a new one.
- **`homerun repo add owner/repo --public=false`** takes it back; running jobs finish first. Removing the repo does, too.

What you should do:

- **Let GitHub ask you first.** In the repo, *Settings > Actions > General > Approval for running fork pull request workflows from contributors*, choose **Require approval for all external contributors**, and look at the change before you approve, workflow files included. The other choices let in anybody who had one small fix merged. `homerun` looks every few minutes and warns in `homerun status` if it is not chosen.
- **Avoid `pull_request_target`, and `workflow_run` after pull requests.** GitHub runs them without asking and with your secrets. If they check out the pull request's code, a stranger has both.
- **Keep strangers' code out of trusted jobs.** A push, a schedule or a manual start gets the cache, whatever it then checks out. A `workflow_dispatch` or nightly job that fetches a pull request's code lets that code read the cache, and on the default branch also change it for all later jobs. The same goes for a push by a bot, such as one that updates dependencies: its branch is in your repo, so its jobs read the cache.
- **Keep GitHub's runners for pull requests if you can:** `runs-on: ${{ github.event_name == 'pull_request' && 'ubuntu-latest' || vars.CI_RUNNER || 'ubuntu-latest' }}`. They are free for public repos. A stranger can change that line in a pull request, so this saves work, but protects nothing.

## The proof

`internal/network/proof` runs in a fresh VM before any job: at setup, at service start, and when the machine's IPv4 addresses or router change. During a repeated check no new job starts.
It tries this machine (with ports opened for the check), the router, the public address, Tailscale and IPv6, and requires that the internet and DNS work. Missing or odd output counts as failure.
It does not try other devices at home, containers or other VMs; the tests below do that with the same rules.

## Tests

- `go test ./internal/network/...` runs the real rules, helper and proof in an imitation of a home with Docker and Tailscale. It needs no root. It also shows that the proof fails without the block.
- `sudo test/network-drill.sh "$(command -v homerun)"`, in a clone of this repo as all of these, deletes the rules and kills the watcher, the helper and Firecracker while a VM runs, on the real machine, and compares its settings with those of before. It asks first, and refuses while a job runs.
- `sudo test/drill.sh "$(command -v homerun)"` takes the block away on the real machine, and shows that the proof then fails. Without the block, a VM can also reach the machine over IPv6, and the drill fails if the check does not see it.
