# Network interface

The seam between starting job VMs (`internal/firecracker`) and keeping them off the home network.
The Go interface is `network.Network` in `internal/network/network.go`; this page says what its two versions must do.

| Version | Where | For |
|---|---|---|
| Production: tap devices, firewall and jailer, installed as root; see [network-block.md](network-block.md) | `internal/network/jailed` | every repo |
| Rootless: a private network namespace and slirp4netns | `internal/network/rootless` | **testing only**, for repos named on the command line |

The network version also starts, watches and stops the Firecracker process, because a jailed process runs as another user.
Everything about GitHub, the image, the job, disks and memory stays with the caller.

## Order of calls

```
Ready → Reserve → (caller writes files) → Start → Wait → Remove
List after a restart, then Wait or Remove for each ID
```

`List` may include VMs of installations with other folders: the caller only touches those with its own mark in the ID, or a record of its own.
`Remove` must work at every point, more than once, and also when `Start` failed or was never called.
`Place.Dir` must be the same path after a restart of the service: the caller remembers it.

## The VM's folder

`Reserve` returns an empty folder that the service's user can write to. With jailer it can be the jail's root.
All paths in `config.json` are relative, and **Firecracker's working directory must be this folder**, so the same configuration works inside and outside a jail.

| Name | Written by | |
|---|---|---|
| `config.json` | caller | Pass it as `--config-file` |
| `scratch.img`, `cache.img` | caller | Disks. The VM must be able to write to them |
| `cache-base.img` | caller, optional | A disk that several VMs share, as a hard link. Regular, readable by everyone, writable only by its owner (mode 0644 or 0444). `Start` refuses anything else and never changes it. This also holds for one that the caller puts in place later, which nobody checks then; its drive must be read-only |
| `vmlinux`, `rootfs.img` | `Start` | The files named in `VM`, read-only for the VM. The rootless version uses symbolic links; a jail needs hard links or copies |
| `runner.img` | `Start`, if `VM.Runner` is set | Likewise, by that name. In a jail the folder appears as `box`, and only the names above exist beside it, so the configuration says `box/runner.img`; the rootless version makes a link `box` to the folder itself |
| `api.sock` | Firecracker | Pass it as `--api-sock` |
| `v.sock` | Firecracker | The caller must be able to connect to it |
| `console.log` | `Start` | Firecracker's output, at most `VM.ConsoleBytes`. The job controls it |

`VM.Firecracker` is checked against the checksum in `internal/image/tools.json`. Production runs its own root-owned copy with the same checksum, never the caller's file.

A version may also have `MemoryUsed(id string) int`, the MB a VM occupies now, without disk buffers. Without it, the caller assumes the worst when it decides whether another VM may wait.

Do not listen on `v.sock_<port>`. The caller never mounts a disk.

## What `Start` must guarantee

1. The block is in place *before* the VM's process runs, or `Start` fails. There is no switch to go on without it. The VM that tests the block has `VM.Public`, the public address it will try: `Start` blocks that one first, instead of looking it up.
2. The process does not get the service's environment, open files or credential.
3. It survives a restart of the service, and is ended after `VM.Lifetime` even while no service runs.
4. It yields to the machine's other work, for example through its CPU weight, and cannot use more memory than the VM needs, plus some for disk buffers.
5. If it knows why a VM's process ended, such as for lack of memory, it says so in plain words in a file `ended` in the VM's folder, before `Wait` returns.
6. One VM cannot reach another.

## What must be blocked

From inside the VM, with the job being root there and free to change its own addresses and routes:

- every address of the host, including the gateway's end of the link, on every port;
- the host's own public address, because routers often lead it back into the home network;
- `0.0.0.0/8`, `10.0.0.0/8`, `100.64.0.0/10`, `127.0.0.0/8`, `169.254.0.0/16`, `172.16.0.0/12`, `192.0.0.0/24`, `192.168.0.0/16`, `198.18.0.0/15`, `224.0.0.0/3`;
- all of IPv6;
- packets with any source address but the VM's own.

Drop these packets, or answer with ICMP "unreachable". Never answer with a TCP reset: the proof cannot tell it from a host that was reached.
Production should also limit connections per VM.

## The proof

`internal/network/proof` is the same for every version, so none can pass by claiming to.
It picks the targets, opens a TCP and a UDP port on the host for these seconds, supplies a script for the contract's `script` field, and turns the output into a `runner.Proof`.
`internal/firecracker` only boots a VM through this interface, sends that script, collects the `log` output and returns the result.
`runner.Gate` stays closed if any address is reached, if the internet is not, or if a check could not be made.

## Plugging it in

`internal/backend` chooses the version. Without an installed root part, the production version's `Ready` always fails.
The "Network block" step of `internal/system` installs and removes that part.

## Trying real jobs without root

`homerun service --unsafe-test-network owner/repo` and `homerun test --unsafe-test-network owner/repo` use a network for testing only, for the repos named and no others. It must pass the same check. It has no jailer, so a job that breaks out of its VM would have your user's rights: use it only for a repo whose workflows you wrote yourself.

`go test -tags vm ./internal/network/rootless` boots VMs to show that the check passes, and that it fails when rules are missing.

`setup` installs the VM image that [image/build.sh](../image/README.md) left on this machine, or the one in `--image FOLDER`. Without either, it downloads the published one, if there is one for this kind of machine. `HOMERUN_IMAGE_DIR` and `HOMERUN_TOOLS_DIR` (`firecracker` and, for tests, `slirp4netns`) name other folders to start VMs from. All files are checked against checksums.
