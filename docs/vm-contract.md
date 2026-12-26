# VM contract

The interface between the VM image (`image/` in this repo) and whatever starts the VM.
This is **contract version 2**.

- The number rises only when an existing caller would break. A caller refuses a number it does not know.
- Additions keep the number: new optional fields, new message types, and new names in the `features` list of `ready`. A caller uses an addition only if its name is listed.
- Both sides ignore fields and message types they do not know.

| Version | What is different |
|---|---|
| 1 | GitHub's runner is in the image. `image/build.sh` still makes such images |
| 2 | **The image has no runner**, as in every published one. The caller must bring one: see [Runner disk](#runner-disk). All else is as in version 1 |

`homerun` takes both.

One VM runs one job and is then deleted.

## Files

Each build produces one folder per architecture (`arm64`, `x86_64`):

| File | Meaning |
|---|---|
| `vmlinux` | Guest kernel, uncompressed, 4K pages. Firecracker `kernel_image_path`. |
| `rootfs.img` | Read-only root disk, shared by every VM. Treat the format as opaque. |
| `manifest.json` | `contract`, `arch`, `image_version`, `kernel_version`, `boot_args`, and size plus SHA-256 of both files. Version 1 also has `runner_version`, the runner in the image. Version 2 has `runner` instead: the `version`, `size` and `sha256` of GitHub's archive to begin with. |

Check `contract` before use, and the checksums after a download. Replace both files together.

## Virtual machine

- Firecracker 1.19.0 or later, without `--enable-pci`, snapshots or balloon.
- At least 1 vCPU and 1024 MiB. Planned on a Raspberry Pi: 2 vCPUs and 3072 MiB.
- An `entropy` device is recommended.

**Disks, in this order.** The guest identifies them by position.

| Guest | Purpose | Host provides |
|---|---|---|
| `/dev/vda` | Root | `rootfs.img`, `is_root_device: true`, `is_read_only: true` |
| `/dev/vdb` | Scratch, required | A new raw file per job. Contents are ignored: the guest formats it at boot. 4 GiB or more is best; the host may give less, at least 256 MiB, when its disk is nearly full. Delete it afterwards. |
| `/dev/vdc` | Cache, optional | A clone of a cache disk, or a blank (all zero) raw file, which the guest formats. 2 GiB or more, in whole MiB. |
| `/dev/vdd` | Cache base, optional | A cache disk that several VMs may read at once, `is_read_only: true`. `/dev/vdc` then takes the changes. Needs the feature `cache_base`. |
| next free one | Runner | A disk with GitHub's runner, `is_read_only: true`, after all other disks. The `start` message names it. Optional in version 1, for a newer runner than the image's; needs the feature `runner_disk`. Required for a job in version 2. |

Without a cache disk, everything goes to the scratch disk.
Make a cache disk larger than what you keep of it, by at least the size of the scratch disk: the workspace, containers and Docker's data are on it, and a job must not have less room because of its cache.
Scratch and cache files may be sparse, but preallocate them if a job must not be able to fill the host.

To boot a VM before its job is known, attach 1 MiB placeholder files as the third and fourth drive and swap in the real ones later. See [Cache disk](#cache-disk).

**Boot arguments.** Use `boot_args` from the manifest and append the network:

```
console=ttyS0 reboot=k panic=1 quiet ro init=/usr/lib/ci-runners/init ip=<guest>::<gateway>:<netmask>::eth0:off:<dns1>[:<dns2>]
```

`<dns1>` must be a public resolver, because VMs may not reach the home network. There is no DHCP client. Leave out `ip=` for a VM without a network.

**vsock.** Attach one vsock device, any `guest_cid` of 3 or more. This is the only control channel.
The serial console is a log for people. The job can write anything to it, so cap its size, never parse it, and strip control characters before showing it: they can take over a terminal. `homerun` replaces them in the consoles that it keeps.

## Control protocol

The guest listens on **vsock port 1024**. The host opens Firecracker's `uds_path`, writes `CONNECT 1024\n`, and reads `OK <port>\n`.
Until the guest is ready the connection closes without `OK`, so retry about every 100 ms.

After `OK`, both sides send one JSON object per line, UTF-8.
Lines from the guest are at most 64 KiB. The host may send up to 1 MiB.

On every connection the guest first sends its current state, so a restarted service can reconnect to a running VM. A new connection replaces the old one.

**Host to guest**, once per VM:

```json
{"type":"start","jit_config":"<encoded_jit_config>","env":{"NAME":"value"},"cache":{"id":"<text>","size":2147483648}}
```

- `jit_config`: the encoded single-use runner configuration from GitHub, unchanged. Its work folder must be `_work`.
- `env`: optional extra environment for the runner. Every job step can read it, so put no host secrets in it.
- `cache`: optional, see [Cache disk](#cache-disk). Without it the guest uses no cache disk, even if one is attached.
- `late_cache`: `true` if the cache disk will be chosen once the job is known. Needs the feature `late_cache`, and excludes `cache`. See [Choosing the disk late](#choosing-the-disk-late).
- `runner`: `{"device":"vde","size":<bytes>}`: the disk with the runner, see [Runner disk](#runner-disk). In version 2, a `jit_config` without it is answered with `error`; a `script` needs none.
- `script`: a shell script to run as the `runner` user, *instead of* `jit_config`. For self-tests. Its output arrives as `log` messages.

**Guest to host:**

| Message | Meaning |
|---|---|
| `{"type":"ready","contract":2,"features":["late_cache","cache_base","runner_disk"],"image_version":"..."}` | Booted, waiting for `start`. |
| `{"type":"running","cache":{"id":"...","state":"warm"}}` | Disks mounted, Docker up, runner started. `cache` is `null` without a cache disk. |
| `{"type":"log","data":"..."}` | Output of a `script`. Never sent for a real job. |
| `{"type":"finished","exit_code":0,"cache":{"id":"...","clean":true}}` | The job is over. With a cache disk, everything that writes was stopped; without one, `cache` is `null`. |
| `{"type":"error","message":"..."}` | `start` was rejected or could not be carried out. The VM then powers off. |

**The end.** After `finished` or `error`, close the connection: this tells the guest that it was heard. The guest then powers off, after 10 seconds at the latest, and the Firecracker process exits.
If no host is connected at that moment, it first waits up to 10 seconds for one.
**Process exit is the final signal.** Without a `finished` before it, treat the job as failed.
If the process is still there 30 seconds after `finished`, kill it. To abandon a VM at any time, kill the process.

## Runner disk

An EROFS file system with the content of GitHub's archive and an empty folder `_work`, all of it owned by 1001:1001. Its runner takes the place of the one in the image, or fills the empty place. The guest reports `error` if it cannot be used, so try a new disk before a job depends on it. `internal/ghrunner` makes them.

**For an image of version 2,** download `actions-runner-linux-ARCH-VERSION.tar.gz` of the `version` in `runner` from the releases of [actions/runner](https://github.com/actions/runner/releases), and use it only if its size and SHA-256 are those in the manifest. The manifest of a published image is part of the signed list of releases. A newer runner is fine, too.

## Cache disk

The guest never opens `/dev/vdc` for its own use until a message from the host names the disk. The host works in this order:

1. Attach the disk at boot, or swap it in with `PATCH /drives/{id}` and wait for the `204` reply.
2. Send `cache` with `id` and `size`. The guest waits until the device has exactly `size` bytes, then checks and mounts it. This is what makes a swap safe, so the size must differ from the placeholder's. After 5 seconds with the wrong size it reports `error`.
3. Read `state` in `running`: `warm`, `new` (was blank) or `reset` (was damaged, so the guest formatted it again).
4. Read `clean` in `finished`. `true` means everything that writes was stopped and the disk was unmounted and flushed. Keep the disk only then, and only after the process has exited.

`id` is chosen by the host, at most 200 characters, and has no meaning to the guest, which repeats it. It lets one repo have many disks, such as one per job name.

The guest formats a disk again, and reports `reset`, if it cannot be checked, mounted or emptied, or if less than a quarter of it is free.
Of Docker's data, only images and build layers reach the next job. Containers, volumes and networks never do. If Docker does not start with that data, the guest deletes the data and goes on.

### A base and its changes

For hosts whose file system cannot clone files. Feature `cache_base`.

Attach the cache disk itself, read-only, as `/dev/vdd`, and a blank file as `/dev/vdc`. Then send both sizes:

```json
{"id":"<text>","size":<bytes of /dev/vdc>,"base_size":<bytes of /dev/vdd>}
```

The guest reads from the base and writes to `/dev/vdc`, in the format of Linux's persistent device-mapper snapshots (4 KiB chunks).
Make `/dev/vdc` 1/128 plus 2 MiB larger than the base, so that a job can rewrite everything. A file that fills up earlier breaks the job's disk.
To keep the changes, copy them onto the base while no VM reads it. `internal/cache/changes.go` does this and treats the file as hostile. To drop them, delete the file.

### Choosing the disk late

GitHub decides which waiting job a runner takes, so with one disk per repo *and job* the right disk is known only once the job has started. Feature `late_cache`; the host asks for it with `"late_cache":true` in `start`. `running` then means that the runner waits for its job; Docker is not up yet.

| Direction | Message | Meaning |
|---|---|---|
| Guest to host | `{"type":"job_started","workflow":"...","job":"..."}` | Sent from the runner's job-started hook, before the job's first step. The names are claims by the VM: take the job from GitHub's own message, and use these only for logs. |
| Host to guest | `{"type":"cache","cache":{...}}` | The disk is attached, as in steps 1 and 2. `"cache":null` means go on without one. |
| Guest to host | `{"type":"cache_mounted","cache":{"id":"...","state":"warm"}}` | Docker is up and the job goes on. `cache` is `null` if there is none or it could not be used. |

Always answer: the job waits for up to 60 seconds, and then goes on without a cache. If the disks arrive later than that, they are ignored.
After a reconnect, `job_started` or `cache_mounted` is the current state and is sent again.
`finished` reports the disk as in step 4.

## Trust

The job is root in its VM, so it can forge every message after `start`, including `finished`.

- `exit_code` says nothing about the job. GitHub's own start script returns 0 even when the runner failed to start; 7 means GitHub refused the runner version as too old. Take the job's result from GitHub. `homerun` shows a 7 in its status and waits before the next try, but only while GitHub has reported no job for that runner. With polling, GitHub's word can be missing, so there a 7 is only a hint.
- Decide on the host, from GitHub's data, whether a cache disk may be kept. `clean` is only a necessary condition.
- Never mount a scratch or cache disk on the host, and never listen on `<uds_path>_<port>` sockets.
- Enforce time limits and network blocks on the host.

## Inside the guest

Useful for debugging; not something a caller may rely on.

- User `runner` (uid 1001) with passwordless sudo and access to Docker; runner in `/opt/actions-runner`, which is empty in version 2. A runner disk is mounted in `/run/ci-runners/runner`, with an overlay from there over that folder.
- The root is `rootfs.img` with an overlay on the scratch disk.
- The cache disk is mounted at `/opt/actions-runner/_work`, or at `_work/<repo>` if it was chosen late, with everything that persists in its `_ci` folder. `_work/_ci` always leads there. It holds Docker's and containerd's data, the workspace (emptied before each job), `/opt/hostedtoolcache`, the pnpm, npm, pip, mise, Playwright and Gradle caches, and the Android SDK that a job installs.
