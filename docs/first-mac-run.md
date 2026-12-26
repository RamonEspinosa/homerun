# First run on a real Mac

Mac support was written without a Mac. This list tests, one by one, what only a Mac can show. Go in order, and stop at the first surprise: open an issue with what you saw, without tokens or names of private repos. Use a repo whose workflows you wrote yourself.

`D` below is the folder with the VMs: `D=~/.local/state/homerun/mac`. To call Tart as `homerun` does, use `TART_HOME=$D/tart tart ...`.

## Before setup

- [ ] `sw_vers -productVersion` says 26 or later, and `uname -m` says `arm64`.
- [ ] `df -h ~` shows 190 GB free, or 28 GB for Linux jobs only. The macOS image needs 163 GB, and the Linux image is there before it.
- [ ] These print what the program expects: `fdesetup status` ("FileVault is On." or "Off."), `pmset -g` (a line `sleep` with a number, and `autorestart` with one; a MacBook may lack the second, and then ignore what setup says about power cuts), `netstat -rn -f inet` (a line `default`, the router, flags with a `G`).
- [ ] `./install`, then `homerun setup --dry-run`. It changes nothing.

## Setup

Run setup in Terminal on the Mac's own screen, logged in as the user whose jobs these are, and not over SSH: macOS keeps a key for each VM in the login keychain, which must be unlocked.

Start with Linux jobs only: `homerun setup --set macos_image=off`.

- [ ] It explains automatic login and FileVault, asks, and changes neither.
- [ ] Homebrew installs Tart 2.43.0 or later and Softnet 0.26.0 or later. **Assumption:** `tart --version` and `softnet --version` print a version such as `2.43.0`.
- [ ] After the `sudo` step, `ls -lL $(brew --prefix)/bin/softnet` shows `-r-sr-xr-x` and `root`. The `s` is what matters: Homebrew's programs are not writable.
- [ ] The Linux image is prepared. **Assumptions:** the guest agent answers in the unchanged image; its user may use `sudo` without a password; the disk grows to 60 GB (`df -h /` in a VM); public DNS works after the script's change.
- [ ] `ls -ld $D` shows `drwx------`.
- [ ] The network check passes, and then the test job with Docker.

## Is the block real?

The check says so itself; these two show that the check can fail, and that macOS VMs are blocked as well.

- [ ] While a job runs, `ps -axww -o args | grep "[s]oftnet"` shows `--block` with `@host`, `192.168.0.0/16`, `100.64.0.0/10` and your public address.
- [ ] A VM without the rules reaches the router. This proves that the address is worth trying:
  ```sh
  export TART_HOME=$D/tart
  tart clone image-linux open-test
  tart run open-test --no-graphics &
  sleep 60
  tart exec open-test ping -c 2 192.168.1.1     # your router: it answers
  tart stop open-test && tart delete open-test
  ```
- [ ] Take Softnet's right away: `sudo chmod u-s "$(readlink -f "$(brew --prefix)/bin/softnet")"`. `homerun test` must fail and name Softnet. `homerun setup` repairs it.
- [ ] Later, in a real macOS job, run the steps below. All but the last must fail. **A port that nobody answers on fails anyway, and proves nothing.** So first run `nc -vz` from another computer in the home network, to your router's port 80 and to port 5000 of the Mac's address there (AirPlay Receiver), and from the Mac itself for the Tailscale and IPv6 lines. Where that does not connect, use a port that does, such as 22 with Remote Login turned on.
  ```sh
  nc -vz -G 5 192.168.1.1 80                                       # your router
  nc -vz -G 5 "$(route -n get default | awk '/gateway/{print $2}')" 5000   # the Mac, AirPlay
  nc -vz -G 5 100.100.100.100 80                                   # Tailscale
  nc -6 -vz -G 5 2606:4700:4700::1111 443                          # IPv6
  nc -vz -G 5 github.com 443
  ```

- [ ] With a VPN that has routes of its own, or in a network with public addresses, compare `netstat -rn -f inet` with the list after `--block` of a job that starts now. Each destination is in it, or in one of its larger ranges, except `default` and lines with a `W` in their flags. **Assumptions:** netstat shortens networks as in `10.8/16`, and a line with a `W` always belongs to a network that has a line of its own.
- [ ] In a job, `nc -vz -G 5` to a server behind that VPN fails, while it connects from the Mac itself.
- [ ] No line `the route ... cannot be read` is in `service.log`.

## A Linux job

- [ ] While jobs start and end, `service.log` never says "the network changed". **Assumption:** the bridges that macOS makes for VMs are named `bridge100` and up; see `ifconfig` while one runs.
- [ ] `launchctl print gui/$(id -u)/homerun` shows the service running, and `homerun status` shows each repo as listening.
- [ ] A small workflow with `runs-on: ci-linux-arm64` runs and passes, and one with `docker run`.
- [ ] While it runs, `ps -axww -o args | grep "[t]art exec"` shows no long encoded text. **Assumption:** the runner's configuration, about 10 KB, arrives whole through `tart exec -i`.
- [ ] The job goes on after `tart exec` has ended. **Assumption:** the runner's own process group survives the end of that connection.
- [ ] Afterwards `ls $D/tart/vms $D/runs` shows only images.

## Restarts

- [ ] With a job of five minutes running, `launchctl kickstart -k gui/$(id -u)/homerun`. The job passes, and `homerun status` still shows it. **Assumption:** launchd leaves the VM's process alone.
- [ ] The same with `homerun update`.
- [ ] Restart the Mac during a job. After the login, nothing is left in `$D/runs`, and the next job runs. **Assumption:** `tart run` works from a login service, with the keychain unlocked.
- [ ] Kill a test: `homerun test`, and `kill -9` its process while the VM runs. Within 20 minutes the service has removed it: nothing named `check-` is in `$D/tart/vms` or `$D/runs`.
- [ ] Cancel a job on GitHub. Its VM is gone within two minutes.

## macOS jobs

`homerun setup --set macos_image=auto`.

- [ ] It checks the disk first, then downloads for hours. Note the size of `$D` afterwards: `du -sh $D`. **Assumption:** 160 GB are enough.
- [ ] Until the image is there, Linux jobs run, and `homerun status` says why macOS jobs do not. Afterwards they start without a restart.
- [ ] The image is prepared. **Assumptions:** the VM logs in by itself, also with the new serial number that each copy gets, so the agent starts; `networksetup` sets DNS; the VM shuts down when told to.
- [ ] The test job finds Xcode. **Assumption:** a login shell has the tools in its `PATH`.
- [ ] A workflow with `runs-on: ci-macos-arm64` runs. Note how long its VM takes to start (`service.log`, "VM took a job").
- [ ] The simulator test of [mac-jobs.md](mac-jobs.md) passes. **Assumption:** processes started by the agent may use the simulator.
- [ ] A signed build passes, with secrets from GitHub.
- [ ] Three macOS jobs and two Linux jobs at once: never more than two macOS VMs run, and all jobs finish.
- [ ] `ioreg -l | grep IOPlatformSerialNumber` shows a different number in two macOS jobs at once.
- [ ] `homerun test` while two macOS jobs run says that it waits, and passes once one has ended.
- [ ] With another macOS VM of your own running outside `homerun`, the message names Apple's limit.

## Living with it

- [ ] Leave the Mac alone for a night with `sudo pmset -a sleep 0`. A job in the morning starts at once.
- [ ] `homerun setup --refresh-images` during a job: the job passes, and the next one uses the new image.
- [ ] `homerun uninstall` leaves no folder `$D`, no service and nothing registered on GitHub.

When all of it passes, take the warnings out of `docs/mac.md`, `docs/mac-jobs.md`, `docs/guide.md`, the README and `internal/cli/mac.go`.
