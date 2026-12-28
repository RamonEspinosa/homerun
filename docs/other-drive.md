# Let jobs write to a USB drive

Jobs write a lot, which is slow on an SD card and wears it out. `use-drive` moves everything that VMs write to a USB drive: their disks, the caches and a copy of the VM image. The card keeps the program, settings, logs and the original image.

**The drive is erased, and is then for `homerun` only.** Nothing on it is worth a backup.

## Which drive

- **An SSD is the right choice.** Jobs write in many places at once.
- **A hard disk works, but expect slow spells.** Many 2.5-inch disks overlap their tracks (SMR). They write quickly until their buffer area is full, and then can fall to a few MB/s until they had time to tidy up. The Seagate ST1000LM048 is sold as such a disk. Run one job at a time, and compare a real job before you rely on it. The card itself gets relief either way.
- **Power:** a drive needs the most while it is busy, and a hard disk also when it starts to spin. A drive with too little power looks fine until then, and then drops off USB. On a Raspberry Pi 5, use the 5 A power supply, and for a hard disk a USB hub with its own power supply.

## Use a drive

1. Get the current version, and the script `use-drive`, which is only in the repo:

   ```sh
   homerun update
   cd ~ && git clone https://github.com/RamonEspinosa/homerun && cd homerun
   ```

   If you have the folder already, run `git pull --ff-only` in it instead of the second line. If you built `homerun` from source, run `./install` there in place of `homerun update`.
2. Connect the drive, and find its name by its size and model:

   ```sh
   ./use-drive
   ```

3. Erase it and use it, here for `/dev/sda`:

   ```sh
   sudo ./use-drive /dev/sda
   ```

   It shows the drive once more, asks you to type its name, erases it and **tests it for 10 minutes**. Only a drive that passes is used. Plan 15 to 30 minutes, in which jobs wait at GitHub. It refuses anything that is not a whole USB drive or that is in use, so it cannot erase the disk that this machine runs from. It also refuses while a job runs.

4. Make the folders on the drive and test everything in a VM:

   ```sh
   homerun setup
   ```

Nothing is copied. Caches start empty, and the old ones on the card are deleted.

**Check:** `homerun status` shows no problem, and `df -h /var/lib/homerun` shows the size of the drive.

### The test

Large and scattered writes, reads and small synced writes go on at the same time, and what is read must be what was written. Every 5 seconds a line shows the speed of those seconds; `NO ANSWER` means that the drive is stuck. After 20 seconds without an answer (60 for a synced write, which is slow on some drives), or at the first error, the drive has failed.

- **It failed:** the machine goes on without the drive with `homerun setup`. Before another try, use a powered hub, another cable or another case. A drive that failed once is not worth the trouble without such a change.
- **It passed, but the slowest writing is below 10 MB/s:** jobs will wait for this drive at times. An SSD would not do that.

## Go back to the card

In the folder of the repo:

```sh
sudo ./use-drive back && homerun setup
```

This also works when the drive is broken or gone. `homerun uninstall` takes the drive out of use, too. Both leave its content; erase it with any tool, after connecting it again.

## When the drive is missing

| What happens | Result |
|---|---|
| It is missing when the machine starts | The machine starts as always. No job runs, and `homerun status` says why. Jobs wait in GitHub's queue for up to a day |
| It is unplugged or drops out during a job | The job is lost, and no new one starts. Nothing goes to the card instead. A drive that is stuck but still connected is given up by the kernel, often only after a minute; until then, jobs just hang |
| It is back: unplug it and connect it again | **Neither `sudo` nor a restart is needed.** Jobs run again after some minutes at most: the drive is checked, then the network block. If `homerun status` still says that the drive is missing, run `sudo systemctl start homerun-drive.service`. If that fails, the USB port may be stuck, and only a restart helps |
| It reports errors | No new job starts. Restart the machine: the drive is checked and repaired before it is used. If the errors come back, replace it |
| It cannot be repaired | It is not mounted. `systemctl status homerun-drive` shows why. Erase it again with `sudo ./use-drive /dev/NAME`, or go back to the card |
| The power fails | Caches and the copy of the image are deleted at the next start, because many USB bridges say that data is on the disk before it is |

Other programs do not use the drive, so they do not notice any of this.

## What it changes

| File | Does |
|---|---|
| `/etc/systemd/system/homerun-drive.service` | Checks the drive and mounts it at `/var/lib/homerun` when it appears, by its UUID and serial number. No other unit waits for the drive except `homerun` |
| `/etc/udev/rules.d/80-homerun-drive.rules` | Hides the drive from the desktop, and makes disk tools ask for an administrator's password before they change it, by its serial number. Names it `/dev/homerun-drive`. Another drive in the same case may be hidden, too |
| `/var/lib/homerun/drive-missing` | Lies on the card below the drive, so it can be seen only when the drive is not mounted |

**One mount, not two.** VMs get the image and caches as hard links, and Linux allows none between two mounts, even of the same drive. So caches move to `/var/lib/homerun/images/cache` whenever they could not be linked from your home folder.

**Root's trust.** Root uses folders on the drive as it did on the card: they have the same owners, and set-user-ID programs do not work there. The rule for the desktop matters, because its disk tools let a normal user format a USB drive, and so choose what root finds on it. They also let that user attach a file as a drive with the same UUID, so the serial number must match, too. Not prevented: whoever can take the drive away and change it on another computer could get root on this machine, as with the SD card.
