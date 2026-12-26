#!/usr/bin/env python3
"""Start a Firecracker VM without root, to build and test the image.

For development only: production VMs need jailer and a host firewall.
Networking uses slirp4netns inside a private user and network namespace, where
nftables rules block private addresses, so test VMs cannot reach the LAN.
"""
import argparse
import collections
import json
import os
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time

GUEST_IP, GATEWAY = "10.200.0.2", "10.200.0.1"
NETWORK_ARG = f"ip={GUEST_IP}::{GATEWAY}:255.255.255.252::eth0:off:1.1.1.1:8.8.8.8"

# Runs as "root" of a new namespace that owns nothing on the host.
NAMESPACE_SETUP = f"""
set -e
PATH=$PATH:/usr/sbin:/sbin
for _ in $(seq 100); do ip link show slirp0 >/dev/null 2>&1 && break; sleep 0.05; done
ip tuntap add fc0 mode tap
ip addr add {GATEWAY}/30 dev fc0
ip link set fc0 up
echo 1 > /proc/sys/net/ipv4/ip_forward
nft -f - <<'RULES'
table ip vm {{
  chain input {{ type filter hook input priority 0; policy accept; iifname "fc0" drop; }}
  chain forward {{
    type filter hook forward priority 0; policy drop;
    ct state established,related accept
    ip daddr {{ 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16,
               172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/3 }} drop
    iifname "fc0" oifname "slirp0" accept
  }}
  chain postrouting {{ type nat hook postrouting priority 100; oifname "slirp0" masquerade; }}
}}
RULES
exec "$@"
"""


class VM:
    def __init__(self, tools, config, network, log):
        self.dir = tempfile.mkdtemp(prefix="vm-", dir=os.environ.get("VM_RUN_DIR"))
        self.api = os.path.join(self.dir, "api.sock")
        self.vsock = os.path.join(self.dir, "v.sock")
        self.slirp = None
        if network:
            config["network-interfaces"] = [{"iface_id": "eth0", "host_dev_name": "fc0"}]
            config["boot-source"]["boot_args"] += " " + NETWORK_ARG
        if "vsock" in config:
            config["vsock"]["uds_path"] = self.vsock
        config["boot-source"]["boot_args"] += " " + config["boot-source"].pop("init_args", "")
        path = os.path.join(self.dir, "config.json")
        with open(path, "w") as f:
            json.dump(config, f)
        command = [os.path.join(tools, "firecracker"), "--api-sock", self.api, "--config-file", path]
        # Low priority: whatever else the machine does comes first.
        prefix = ["nice", "-n", "15", "ionice", "-c", "3"]
        if network:
            command = ["unshare", "--user", "--map-root-user", "--net",
                       "sh", "-c", NAMESPACE_SETUP, "sh"] + command
        self.started = time.monotonic()
        self.process = subprocess.Popen(prefix + command, stdin=subprocess.DEVNULL,
                                        stdout=log, stderr=subprocess.STDOUT)
        if network:
            self._wait_for_namespace()
            self.slirp = subprocess.Popen(
                [os.path.join(tools, "slirp4netns"), "--configure", "--mtu=1500",
                 "--disable-host-loopback", str(self.process.pid), "slirp0"],
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    def _wait_for_namespace(self):
        mine = os.readlink("/proc/self/ns/net")
        for _ in range(200):
            try:
                with open(f"/proc/{self.process.pid}/uid_map") as f:
                    mapped = f.read().strip()
                if mapped.startswith("0 ") and os.readlink(f"/proc/{self.process.pid}/ns/net") != mine:
                    return
            except OSError:
                pass
            time.sleep(0.02)
        raise RuntimeError("could not create a user and network namespace")

    def patch_drive(self, drive, path):
        body = json.dumps({"drive_id": drive, "path_on_host": path})
        with socket.socket(socket.AF_UNIX) as s:
            s.connect(self.api)
            s.sendall(f"PATCH /drives/{drive} HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\n"
                      f"Content-Length: {len(body)}\r\n\r\n{body}".encode())
            reply = s.recv(4096).decode()
        if " 204 " not in reply:
            raise RuntimeError(f"PATCH /drives failed: {reply}")

    def connect(self, port=1024, timeout=60):
        """Open the control channel; retry until the guest is ready."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline and self.process.poll() is None:
            s = socket.socket(socket.AF_UNIX)
            try:
                s.connect(self.vsock)
                s.sendall(f"CONNECT {port}\n".encode())
                reply = b""
                while not reply.endswith(b"\n"):
                    byte = s.recv(1)
                    if not byte:
                        break
                    reply += byte
                if reply.startswith(b"OK "):
                    return s
            except OSError:
                pass
            s.close()
            time.sleep(0.05)
        raise RuntimeError("the guest did not answer on vsock")

    def close(self):
        for p in (self.process, self.slirp):
            if p and p.poll() is None:
                p.kill()
                p.wait()
        shutil.rmtree(self.dir, ignore_errors=True)


class Watch:
    """Notes how long a process's main thread does not get back to waiting for
    events. For Firecracker that is the one thread that serves all devices."""

    def __init__(self, name, pid):
        self.name, self.pid, self.began = name, pid, time.monotonic()
        self.stretches = []  # (seconds, when it began, what it was seen doing)
        self.stop = threading.Event()
        self.thread = threading.Thread(target=self._run, daemon=True)
        self.thread.start()

    def _look(self):
        """What the thread does now: its state, and for a stuck one where and on which file."""
        with open(f"/proc/{self.pid}/stat") as f:
            state = f.read().rpartition(")")[2].split()[0]
        if state in "SR":
            return state
        try:
            with open(f"/proc/{self.pid}/wchan") as f:
                state += " in " + f.read()
            with open(f"/proc/{self.pid}/syscall") as f:
                call = f.read().split()
            state += f", system call {call[0]}"
            state += " on " + os.path.basename(os.readlink(f"/proc/{self.pid}/fd/{int(call[1], 16)}"))
        except (OSError, IndexError, ValueError):
            pass
        return state

    def _run(self):
        since, seen = None, collections.Counter()
        while not self.stop.wait(0.02):
            try:
                state = self._look()
            except OSError:
                break
            now = time.monotonic()
            if state != "S":
                since = since or now
                seen[state] += 1
            elif since:
                self.stretches.append((now - since, since - self.began, seen))
                since, seen = None, collections.Counter()
        if since:
            self.stretches.append((time.monotonic() - since, since - self.began, seen))

    def report(self):
        self.stop.set()
        self.thread.join()
        for seconds, at, seen in sorted(self.stretches, key=lambda s: -s[0])[:3]:
            what = "; ".join(f"{n}x {state}" for state, n in seen.most_common(3))
            print(f"WATCH {self.name}: busy or stuck for {seconds:.1f} s at {at:.0f} s: {what}")


def hold(pid, path, calls, seconds):
    """Hold one read or write of a file for so long, as a slow disk would. Attaches
    to the main thread only, so the VM's processors run on."""
    return subprocess.Popen(["strace", "-qq", "-o", "/dev/null", "-p", str(pid), "-P", path, "-e", "trace=" + calls,
                             "-e", f"inject={calls}:delay_enter={seconds}s:when=50"])


def forget(path, stop):
    """Keep a file out of this machine's memory, as other programs' data would."""
    fd = os.open(path, os.O_RDONLY)
    while not stop.wait(0.2):
        os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_DONTNEED)
    os.close(fd)


def base_config(kernel, boot_args, drives, cpus, memory):
    return {
        "boot-source": {"kernel_image_path": os.path.abspath(kernel), "boot_args": boot_args},
        "drives": [{"drive_id": name, "path_on_host": os.path.abspath(path),
                    "is_root_device": name == "rootfs", "is_read_only": read_only}
                   for name, path, read_only in drives],
        "machine-config": {"vcpu_count": cpus, "mem_size_mib": memory},
        "entropy": {},
    }


def add_overlay(config, folder, path):
    """Copy a folder over the image at boot, to try changes without a rebuild."""
    with open(path, "wb") as f:
        f.truncate(16 << 20)
    subprocess.run(["fakeroot", "/usr/sbin/mke2fs", "-q", "-t", "ext4", "-d", folder, path], check=True)
    config["drives"].append({"drive_id": "overlay", "path_on_host": path,
                             "is_root_device": False, "is_read_only": True})
    device = "/dev/vd" + "abcdef"[len(config["drives"]) - 1]
    init = "init=/usr/lib/ci-runners/init"
    args = config["boot-source"]["boot_args"]
    # Kernel arguments cannot come after the program's own, so move it to the end.
    config["boot-source"]["boot_args"] = args.replace(init, "init=/bin/bash")
    config["boot-source"]["init_args"] = (
        f'-- -c "mount -o ro {device} /mnt; mount -t tmpfs tmpfs /tmp;'
        f" sed '/^cd /i cp -r --remove-destination /mnt/usr /mnt/etc /.ci/root/' /mnt/usr/lib/ci-runners/init > /tmp/init;"
        ' exec bash /tmp/init"')


def build(args):
    """Boot the build VM and wait for it to end. Its verdict is in the log."""
    config = base_config(args.kernel, "console=ttyS0 reboot=k panic=1 quiet rw init=/init",
                         [("rootfs", args.root, False), ("input", args.input, True),
                          ("output", args.output, False)], args.cpus, args.memory)
    with open(args.log, "wb") as log:
        vm = VM(args.tools, config, True, log)
        try:
            vm.process.wait()
        finally:
            vm.close()
    with open(args.log, "rb") as log:
        return 0 if b"BUILD-VM: success" in (line.strip() for line in log) else 1


def run(args):
    """Act as the host side of docs/vm-contract.md for one job."""
    with open(os.path.join(args.image, "manifest.json")) as f:
        manifest = json.load(f)
    if manifest["contract"] not in (1, 2):
        sys.exit("unsupported contract version")
    if args.jit_config:
        with open(args.jit_config) as f:
            start = {"type": "start", "jit_config": f.read().strip()}
    else:
        with open(args.script) as f:
            start = {"type": "start", "script": f.read()}
    start["env"] = dict(item.split("=", 1) for item in args.env)

    work = tempfile.mkdtemp(prefix="disks-", dir=os.environ.get("VM_RUN_DIR"))
    vm, held, watches, stop = None, None, [], threading.Event()
    result = 1
    try:
        def blank(name, size):
            path = os.path.join(work, name)
            with open(path, "wb") as f:
                f.truncate(size)
            return path

        drives = [("rootfs", os.path.join(args.image, "rootfs.img"), True),
                  ("scratch", blank("scratch.img", args.scratch_gib << 30), False)]
        if args.cache:
            # Boot with placeholders and swap later, as a waiting VM would.
            drives += [("cache", blank("placeholder.img", 1 << 20), False), ("base", blank("placeholder-base.img", 1 << 20), True)]
        if args.make_disk:
            drives += [("made", args.make_disk, False), ("source", args.source, True)]
        if args.runner:
            start["runner"] = {"device": "vd" + "abcdef"[len(drives)], "size": os.path.getsize(args.runner)}
            drives.append(("runner", args.runner, True))
        config = base_config(os.path.join(args.image, "vmlinux"), manifest["boot_args"],
                             drives, args.cpus, args.memory)
        if args.io_engine:
            for drive in config["drives"]:
                if drive["is_read_only"] and args.sync_root:
                    continue
                drive["io_engine"] = args.io_engine
        if args.overlay:
            add_overlay(config, args.overlay, os.path.join(work, "overlay.img"))
        config["vsock"] = {"guest_cid": 3, "uds_path": ""}
        with open(args.console, "wb") as log:
            vm = VM(args.tools, config, not args.no_network, log)
            stream = vm.connect()
            began = vm.started
            if args.watch:
                watches = [Watch("firecracker", vm.process.pid)] + ([Watch("slirp4netns", vm.slirp.pid)] if vm.slirp else [])
            if args.forget_root:
                threading.Thread(target=forget, args=(os.path.join(args.image, "rootfs.img"), stop), daemon=True).start()
            send = lambda message: stream.sendall((json.dumps(message) + "\n").encode())

            def attach():
                vm.patch_drive("cache", os.path.abspath(args.cache))
                cache = {"id": os.path.basename(args.cache), "size": os.path.getsize(args.cache)}
                if args.base:
                    vm.patch_drive("base", os.path.abspath(args.base))
                    cache["base_size"] = os.path.getsize(args.base)
                return cache

            for line in stream.makefile("r", encoding="utf-8", errors="replace"):
                message = json.loads(line)
                if message["type"] == "log":
                    if args.hold_write and not held:  # Not before, or it would hit the start of Docker.
                        held = hold(vm.process.pid, os.path.join(work, "scratch.img"), "write,writev,pwrite64,pwritev,pwritev2", args.hold_write)
                    if args.hold_read and not held:
                        held = hold(vm.process.pid, os.path.abspath(os.path.join(args.image, "rootfs.img")), "read,readv,pread64,preadv,preadv2", args.hold_read)
                    sys.stdout.write(message["data"])
                    sys.stdout.flush()
                    continue
                print(f"[{time.monotonic() - began:7.2f}s] {json.dumps(message)}", flush=True)
                if message["type"] == "ready":
                    time.sleep(args.wait)
                    if args.late:
                        start["late_cache"] = True
                    elif args.cache:
                        start["cache"] = attach()
                    began = time.monotonic()  # Now measure from the job's arrival.
                    send(start)
                elif message["type"] == "job_started":
                    send({"type": "cache", "cache": attach() if args.cache else None})
                elif message["type"] in ("finished", "error"):
                    result = message.get("exit_code", result)
                    stream.shutdown(socket.SHUT_RDWR)  # The guest waits for that.
            vm.process.wait(timeout=30)
            for w in watches:
                w.report()
            print(f"[{time.monotonic() - began:7.2f}s] VM ended, status {vm.process.returncode}")
    finally:
        stop.set()
        if held and held.poll() is None:
            held.terminate()
            held.wait()
        if vm:
            vm.close()
        shutil.rmtree(work, ignore_errors=True)
    return result


def main():
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(143))
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--tools", required=True, help="folder with firecracker and slirp4netns")
    parser.add_argument("--cpus", type=int, default=2)
    parser.add_argument("--memory", type=int, default=2048, help="MiB")
    commands = parser.add_subparsers(required=True)
    p = commands.add_parser("build", help="run the build VM (used by build.sh)")
    for name in ("kernel", "root", "input", "output", "log"):
        p.add_argument("--" + name, required=True)
    p.set_defaults(action=build)
    p = commands.add_parser("run", help="run one job in a VM")
    p.add_argument("--image", required=True, help="folder with vmlinux, rootfs.img, manifest.json")
    p.add_argument("--script", help="shell script to run as the runner user")
    p.add_argument("--jit-config", help="file with a single-use runner configuration")
    p.add_argument("--cache", help="cache disk file, changed in place")
    p.add_argument("--base", help="shared cache disk, never changed; --cache then takes the changes")
    p.add_argument("--runner", help="disk with the runner that the image lacks, or with a newer one")
    p.add_argument("--make-disk", help="file that --script fills, as /dev/vdc; --source is then /dev/vdd. Not with --cache")
    p.add_argument("--source", help="see --make-disk")
    p.add_argument("--late", action="store_true", help="attach the cache only once the job has started")
    p.add_argument("--scratch-gib", type=int, default=8)
    p.add_argument("--env", action="append", default=[], metavar="NAME=VALUE")
    p.add_argument("--wait", type=float, default=0, help="seconds to idle before the job arrives")
    p.add_argument("--console", default="/dev/null", help="file for the serial console")
    p.add_argument("--overlay", help="development: folder to copy over the image at boot")
    p.add_argument("--no-network", action="store_true")
    p.add_argument("--io-engine", choices=("Sync", "Async"), help="how Firecracker works on the disks")
    p.add_argument("--watch", action="store_true", help="report when Firecracker or slirp4netns got stuck, and on what")
    p.add_argument("--sync-root", action="store_true", help="leave read-only disks out of --io-engine")
    p.add_argument("--forget-root", action="store_true", help="keep the root disk out of this machine's memory, so that every read waits for the disk")
    p.add_argument("--hold-read", type=int, metavar="SECONDS", help="like --hold-write, for a read of the root disk")
    p.add_argument("--hold-write", type=int, metavar="SECONDS", help="after the first output of --script, hold one write to the scratch disk (needs strace)")
    p.set_defaults(action=run)
    args = parser.parse_args()
    if args.action is run and bool(args.script) == bool(args.jit_config):
        parser.error("give either --script or --jit-config")
    sys.exit(args.action(args))


if __name__ == "__main__":
    main()
