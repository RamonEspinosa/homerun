# Installing on Linux: the details

The [README](../README.md#quick-start) has the steps, and the [guide](guide.md#set-up) explains them. This page is for rented machines, for machines you reach over SSH, and for other systems.

**One x86 machine has run it so far:** a laptop with Ubuntu 24.04. A web and an Android job passed there, also `homerun test` and the web job after a restart. A Raspberry Pi runs real jobs, too. A rented machine and other systems are untested.

## Rent a machine

A virtual machine works only if the provider offers *nested virtualization*. Take 4 CPUs, 16 GB memory and a 100 GB disk. Look up the price first, and set a budget alarm: it costs money until you delete it.

- Google Cloud, in its Cloud Shell. Not the types E2 or ARM, and of the AMD ones only N4D:

  ```sh
  gcloud compute instances create homerun --zone=us-central1-a --machine-type=n2-standard-4 \
    --enable-nested-virtualization --image-family=ubuntu-2404-lts-amd64 --image-project=ubuntu-os-cloud \
    --boot-disk-size=100GB --boot-disk-type=pd-ssd
  gcloud compute ssh homerun --zone=us-central1-a
  ```

- Amazon: for example `m7i.xlarge` or `m8i.xlarge`, with *Advanced details > Nested virtualization > Enable*.
- A rented physical ("dedicated" or "bare metal") server needs nothing special.

Log in as a normal user with `sudo`, not as root. If the machine has only root, make one with `adduser NAME && usermod -aG sudo NAME`, then log in as NAME.

**You should see** a number above 0, and then a file name:

```sh
grep -cwE 'vmx|svm' /proc/cpuinfo; ls /dev/kvm
```

If not, stop: the machine does not offer virtualization. Nested virtualization is slower, by 10% or more according to Google. If VMs start slowly, look at the x86 notes in Firecracker's [host setup](https://github.com/firecracker-microvm/firecracker/blob/v1.19.0/docs/prod-host-setup.md).

**Make a token for this machine only**, with a short lifetime, so that you can revoke it alone.

### Give it back

First delete `CI_RUNNER` in every repo, or their jobs wait for a machine that is gone. Then run `homerun uninstall`, because nothing can sign off from GitHub once the machine is gone. Last, delete the machine. Stopping it is not enough, because its disk still costs money.

```sh
gcloud compute instances delete homerun --zone=us-central1-a       # Google; also deletes its disk
gcloud compute instances list; gcloud compute disks list           # must not show it any more
```

On Amazon, choose *Terminate*, then look under *Volumes* and *Elastic IPs* for leftovers. Then delete the machine's token on GitHub: **Settings > Developer settings > Personal access tokens**.

## Can this lock me out of SSH?

The rules cannot: those for traffic to and from the machine apply only to the network devices of job VMs, named `homerun1` and up. The machine's other firewall rules stay, except for one added rule about forwarded job traffic. A machine that forwarded no packets before still forwards none for others. A test holds a connection open while the rules are loaded, loaded again and removed, and opens new ones each time (`internal/network/root/world_test.go`).

Still, before `homerun setup` open a second SSH window and leave it open. When setup is done, open a third. If that fails, take everything back in the second:

```sh
sudo ~/.local/bin/homerun system remove && echo REMOVED
```

It needs no internet and can be repeated. If it does not say `REMOVED`:

```sh
sudo systemctl disable homerun.service homerun-root.socket homerun-net.service; sudo reboot
```

No firewall rule of `homerun` survives a restart by itself.

## Build the image faster

You need no build: an image is published for Intel, AMD and ARM. If you want your own: [The build](guide.md#build-the-vm-image) uses 3 CPUs and 2.5 GB of memory. With more, it is faster:

```sh
BUILD_CPUS=$(nproc) BUILD_MEMORY=4096 image/build.sh && image/test/run.sh
```

Only the build needs the group `kvm` and Ubuntu's `sysctl` line; running jobs does not. The next image build, [perhaps in a year](runner-updates.md#does-an-image-never-need-replacing), needs both again. The `sysctl` lasts until the next restart. To take both back, unless you were in the group before:

```sh
sudo gpasswd -d "$USER" kvm
sudo sysctl kernel.apparmor_restrict_unprivileged_userns=1
```

## Try it with a real job

Put this into a private repo that the machine serves, as `.github/workflows/try-homerun.yml` on the default branch. On a Raspberry Pi, write `ci-linux-arm64`.

```yaml
name: Try homerun
on: workflow_dispatch
permissions: {}
jobs:
  try:
    runs-on: ci-linux-x64
    steps:
      - run: |
          printf 'FROM alpine:3.22\nRUN apk add --no-cache build-base python3\n' > Dockerfile
          time docker build --progress plain .
```

Start it twice under *Actions*. The second run should be faster and say `CACHED`, and `homerun jobs` lists both.

## Fedora and other systems

- **firewalld** (Fedora, RHEL, and some Ubuntu machines) can drop the jobs' traffic, because no other table can overrule it. With version 2.1.1, the default zone `public` and its `forward: yes`, jobs got out in a simulation, and on the x86 laptop, which runs it. If the internet device is in another zone than the default one, or `forward` is off, setup's check fails with "no internet", and nothing stays installed.
- **SELinux** may stop the boot service from starting a program in your home folder. Not tried on a real machine. Do not turn it off for this; use Ubuntu or Debian for now.
- Without systemd or cgroup v2, `homerun` does not run.
- Docker, ufw and Tailscale need not be installed. If they come later, run `homerun setup` again.
- An emulator without KVM, such as plain QEMU, cannot run it: Firecracker needs KVM.
