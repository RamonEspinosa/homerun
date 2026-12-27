# Signing releases

A machine takes a program or a VM image only if you signed the list that names it. GitHub, the machines and the agents that work on this repo cannot sign. This page is for the owner. [updates.md](updates.md) says what machines do with a release.

- [On Windows](#on-windows), first of all
- [Set it up, once](#set-it-up-once)
- [Add a spare](#add-a-spare)
- [Make a release](#make-a-release), when there is something new
- [If a signer is lost or stolen](#if-a-signer-is-lost-or-stolen)
- [What this does not protect from](#what-this-does-not-protect-from)

## What you need

- **A signing computer**, on which no jobs and no agents run, with git, python3 and ssh-keygen (on a Mac: `xcode-select --install`) and [Go](https://go.dev/dl). For Windows, see [below](#on-windows). The commands expect a clone of this repo in `~/homerun`.
- **A passphrase** of several words. Write it on paper, away from that computer. Nobody can recover it.
- **A place for a spare signer**, with a passphrase of its own: a USB stick, or another computer without jobs and agents. You can start without and [add it later](#add-a-spare). Do that before other people use `homerun`: if your only signer is lost, somebody has to go to every machine.
- **The computer that builds the image:** an Intel or AMD machine, called *the builder* here. It also uploads the release. For an ARM image, also an ARM machine, such as a Raspberry Pi.

A *signer* is a folder with a private part, locked by a passphrase, and a public line. **Never put that folder on the Raspberry Pi**, on any computer that runs jobs or agents, on GitHub or in a synced folder. Let no agent run on the signing computer while you sign.

## On Windows

Use Ubuntu in WSL 2 (`wsl --install -d Ubuntu` in PowerShell) for everything on this page. The project has tried these steps on Linux, but **not yet a signature made in WSL**.

1. In Ubuntu, install the tools, and Go after comparing its checksum with the one on [go.dev/dl](https://go.dev/dl). This is for an Intel or AMD computer.

   ```sh
   sudo apt update && sudo apt install -y git gh curl python3 openssh-client
   cd /tmp && curl -fLO https://go.dev/dl/go1.27.5.linux-amd64.tar.gz
   echo "174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91  go1.27.5.linux-amd64.tar.gz" | sha256sum -c &&
     sudo tar -C /usr/local -xzf go1.27.5.linux-amd64.tar.gz
   ```

   You see `go1.27.5.linux-amd64.tar.gz: OK`.

2. Get the source.

   ```sh
   gh auth login && gh auth setup-git && gh repo clone RamonEspinosa/homerun ~/homerun
   ```

3. Use a short `PATH` in each terminal in which you sign. WSL adds the folders of Windows to it, and `sign.sh` stops if one of them is not a full path.

   ```sh
   export PATH=/usr/local/go/bin:/usr/bin:/bin
   ```

**Keep the signer in the home folder of Ubuntu**, such as `~/homerun-signing`, and never use it from below `/mnt`. Windows drives usually show every file there as readable by all, so ssh-keygen and `sign.sh` refuse the private part. It would also be easy to reach for every Windows program, and for OneDrive. Turn on BitLocker or device encryption if your Windows has it.

## Set it up, once

All on the signing computer, except the last step.

1. Get the newest source.

   ```sh
   cd ~/homerun && git switch main && git pull --ff-only
   ```

   You see `Already up to date.` or a list of files.

2. Make your signer. Only if you have none yet. Type the passphrase twice.

   ```sh
   release/sign.sh create ~/homerun-signing
   ```

   You see `Made ...` and one line that starts with `homerun-release ssh-ed25519`. If you see `this computer runs jobs`, use another computer.

3. Put its public line into the program and turn releases on.

   ```sh
   grep -qxFf ~/homerun-signing/signer-line.txt internal/release/signers.txt ||
     cat ~/homerun-signing/signer-line.txt >> internal/release/signers.txt
   sed -i.bak 's/^var Open = ""$/var Open = "on"/' internal/release/release.go && rm internal/release/release.go.bak
   git diff
   ```

   You see exactly two new lines, with a `+`: one that starts with `homerun-release`, and `var Open = "on"` in place of `var Open = ""`, which has a `-`. Anything else: stop. If the text fills the screen and waits, press `q` to leave it.

4. Send it to GitHub. git needs to know a name and an email address for this, and for signing: see [Your email address](#your-email-address).

   ```sh
   git commit -am "Take signed releases" && git push
   ```

   The last line you see ends with `main -> main`.

5. [Make the first release](#make-a-release). Then, on each machine, build this source once. A program from before takes no releases.

   ```sh
   homerun update --source
   homerun status
   ```

   `Updates` in the status no longer says `off, whatever the setting says`. The program built here is newer than the first release, so the machine keeps it until the next one. Each machine also needs a token that can read this repo: see [the credential](updates.md#the-credential).

## Add a spare

A spare is a second signer, not a copy of the first. Machines take a list from either.

Every step can be repeated, and none writes over a spare that is on the stick already. In the commands, the stick is `/mnt/e`, as drive `E:` is called in WSL. On a Mac it is often `/Volumes/NAME`, on Linux `/media/YOU/NAME`: change it everywhere.

1. On the signing computer, make the spare, with a passphrase of its own. Write that one down, too. Use the script in your signing folder, never the one in the repo: whoever can push could have changed that one, and it would run beside your signer.

   ```sh
   ~/homerun-signing/sign.sh create ~/homerun-spare
   ```

   You see `Made ...` and its public line. `exists already` means that it was made before: go on.

2. Plug in the stick. If WSL does not show it: `sudo mkdir -p /mnt/e && sudo mount -t drvfs E: /mnt/e`. Then pack the spare into one file, which keeps the permissions that a stick made for Windows cannot store.

   ```sh
   test ! -e /mnt/e/homerun-spare.tar && cp ~/homerun-spare/signer-line.txt ~/homerun-signing/spare-line.txt &&
     tar -C ~ -cf /mnt/e/homerun-spare.part homerun-spare &&
     tar -tf /mnt/e/homerun-spare.part >/dev/null &&
     mv -n /mnt/e/homerun-spare.part /mnt/e/homerun-spare.tar && sync && echo PACKED
   ```

   You see `PACKED`. If not, nothing is lost: solve what it says and run it again. If it says nothing at all, there is a `homerun-spare.tar` on the stick already. Go on with step 3, which shows whether it is this spare.

3. **Take the stick out and plug it in again**, so that the next command reads the stick itself and not the memory of the computer. In WSL, run `sudo umount /mnt/e` before you eject it in Windows, and `sudo mount -t drvfs E: /mnt/e` afterwards. Then compare. Only if all is the same, this deletes the spare from the computer.

   ```sh
   tar -tf /mnt/e/homerun-spare.tar >/dev/null &&
     tar -xOf /mnt/e/homerun-spare.tar homerun-spare/release-signer | cmp - ~/homerun-spare/release-signer &&
     tar -xOf /mnt/e/homerun-spare.tar homerun-spare/release-signer.pub | cmp - ~/homerun-spare/release-signer.pub &&
     tar -xOf /mnt/e/homerun-spare.tar homerun-spare/signer-line.txt | cmp - ~/homerun-spare/signer-line.txt &&
     tar -xOf /mnt/e/homerun-spare.tar homerun-spare/sign.sh | cmp - ~/homerun-spare/sign.sh &&
     rm -r ~/homerun-spare && echo SPARE OK
   ```

   You see `SPARE OK`. Eject the stick and keep it in another place. `No such file`: it was deleted before. Leave the stick as it is. If you see anything else, the spare is still on the computer. Give the file on the stick another name and go back to step 2.

4. Put its public line into the program, and look at the change.

   ```sh
   cd ~/homerun && git switch main && git pull --ff-only
   grep -qxFf ~/homerun-signing/spare-line.txt internal/release/signers.txt ||
     cat ~/homerun-signing/spare-line.txt >> internal/release/signers.txt
   git diff
   ```

   You see exactly one new line, with a `+`, that starts with `homerun-release`. Anything else: stop.

   Then open `docs/install.sh` and put the same line into `signers=`, on a line of its own before the closing `'`.

5. Send it to GitHub.

   ```sh
   git commit -am "Add a spare signer" && git push
   ```

6. [Make a release](#make-a-release) of the program. `sign` notes that it changes who may sign. The spare counts on a machine once it has that release.

**Another computer in place of a stick:** pack onto any stick as above, and unpack it there as below. Delete the file only after you saw `UNPACKED` and have signed something with it there.

**To use the spare**, unpack it in the home folder of a computer without jobs and agents, never on the stick. Leave the file on the stick, and sign with `~/homerun-spare/sign.sh`. If the folder is there already, this does nothing; if unpacking was cut short, delete the folder first.

```sh
test ! -e ~/homerun-spare && tar -C ~ -xf /mnt/e/homerun-spare.tar && echo UNPACKED
```

## Make a release

Do this when there is something new, above all a fix for a security hole. Nothing forces you to: machines [keep GitHub's runner current](runner-updates.md) without you. A list is valid for 60 days, so that nobody can keep new versions from your machines for long without their noticing. After that, machines take nothing until you sign a new list, and go on running jobs.

1. **On the builder**, in the folder you cloned, get the newest source and choose what to release.

   ```sh
   git switch main && git pull --ff-only
   ```

   - The program needs a version that was never used, such as `v0.1.0`.
   - A new image needs a new `IMAGE_VERSION` in `image/versions.env`, committed and pushed. Then run `image/build.sh --without-runner && image/test/run.sh`, and wait for `THE IMAGE PASSED` at the very end. The ARM image is [built and tested on an ARM machine and copied to the builder](../image/README.md#an-image-for-both-kinds-of-machines). `publish.sh` refuses an image with [GitHub's runner](runner-updates.md#the-first-runner) in it. Then `python3 -I image/sources.py collect` gets the source that must go with it; do it for `arm64`, too. The [checklist](../image/README.md#checklist-for-a-new-image) has every step.
   - **A list has one image version, for the kinds of machines that it names.** So publish both together. `publish.sh` refuses a list that loses a kind, unless you add `--only`. Then `sign` shows that image with a `-` before each line.
   - Leave out `--program` or `--image` below if that part has nothing new. If neither has, use `--renew` in place of both.

2. **On the builder**, look at what would be released, here for both kinds of machines. The program is always built for both kinds.

   ```sh
   mise exec -- release/publish.sh --image arm64,x86_64 --program v0.1.0
   ```

   You see the files with their checksums, and `DRY RUN`. If a line starts with `WOULD STOP`, solve that first.

3. **On the builder**, upload it. No machine takes it yet.

   ```sh
   mise exec -- release/publish.sh --image arm64,x86_64 --program v0.1.0 --publish
   ```

   You see `Published`, and two commands. Run the first one, which starts with `git switch -c list-`. Its number is the one you need next.

4. **On the signing computer**, check and sign, here for the list with number 1. Use the script in your signing folder, never the one in the repo.

   ```sh
   ~/homerun-signing/sign.sh sign ~/homerun list-1
   ```

   You see what changed since the last list and which commits went in. Then it builds the program again, which takes some minutes, and says `The program is exactly what commit ... gives.`

5. Read it. **Is there a version, a commit or a NOTE that you did not expect? Press Ctrl+C.** To see what a commit changed, open it on GitHub, under Commits. Otherwise type the number of the list, and then your passphrase.

   You see `Signed.` and one command that starts with `git -C`.

6. Run that command.

   You see a line that ends with `-> main`. Main may have moved since the list was made. But if GitHub refuses with `rejected`, it moved after you signed: do steps 4 to 6 again.

7. On a machine, look after some hours, or run `homerun update` to have it at once.

   `homerun status` shows the new version.

### Leave the VM image out

Only if you want to publish the program alone, for example because of the image's [licences](../image/SOURCES.md#open). Machines keep the image they have and get no newer one; everybody then builds it with `image/build.sh`, once: GitHub's runner [stays current by itself](runner-updates.md).

It takes a clear choice in two places. A list that has lost its image in another way is refused.

1. Your signing folder needs a `sign.sh` that knows `--without-image`. If it says `unknown argument`, take the new one: see [When sign.sh changes](#when-signsh-changes).

2. On the builder, in steps 2 and 3 above. Later lists need it no more.

   ```sh
   mise exec -- release/publish.sh --program v0.1.1 --without-image
   ```

3. On the signing computer, in step 4:

   ```sh
   ~/homerun-signing/sign.sh sign ~/homerun list-2 --without-image
   ```

   You see `NOTE: THIS LIST HAS NO VM IMAGE`, and in the changes the image with a `-` before each line.

When you add an image again later, compare its version yourself: `sign` only compares it with the last list, which had none.

### Your email address

Every commit carries a name and an email address, also the ones that `sign.sh` and the `list-` branches make. In a public repo everybody can read them, for ever. In each clone, on the builder and on the signing computer, use the address that GitHub makes for this:

```sh
git config user.name YOUR-GITHUB-NAME
git config user.email "$(gh api user -q '"\(.id)+\(.login)@users.noreply.github.com"')"
git config user.email
```

You see an address that ends with `@users.noreply.github.com`. On GitHub, *Settings > Emails > Block command line pushes that expose my email* refuses a push that forgets it.

## If sign.sh stops

It says why, and has signed nothing. These are not mistakes of yours, but signs that somebody changed the repo or the builder. Do not go on, and find out who made the commit:

- `is not what commit ... gives here`
- `the line 'module' in go.mod is not the expected one`, `not a plain file`, `strange name`, `does not belong there`
- `older than 1.27.5`, unless you chose an older Go yourself
- `its number is ...`, if you did not skip or repeat a list
- `the program is missing`, or `the image is missing` if you did not choose to [leave it out](#leave-the-vm-image-out)

`your PATH has a folder that does not start with /` is harmless in WSL: use the [short `PATH`](#on-windows).

## Building again on another computer

`sign` builds the program again on the signing computer, beside your signer. It is made so that nothing from the repo can run there: the source is copied as plain files, Go runs none of it while building, and it finds no other program to start. What remains is an unknown fault in git, Python or Go itself.

If you do not want that risk, or have no Go there, build it on a third computer, not on the builder, and compare:

1. On the third computer, with Go 1.21 or newer, in a clean clone. Take the commit, version and time from the list that `sign` shows.

   ```sh
   git switch --detach COMMIT
   A=github.com/RamonEspinosa/homerun/internal/app
   export CGO_ENABLED=0 GOOS=linux GOTOOLCHAIN=go$(sed -n 's/^go = "\(.*\)"$/\1/p' mise.toml)
   for GOARCH in arm64 amd64; do export GOARCH
     go build -trimpath -buildvcs=false -o homerun-linux-$GOARCH \
       -ldflags "-X '$A.Version=VERSION' -X '$A.Built=release' -X '$A.CommitTime=TIME' -X '$A.Repo=RamonEspinosa/homerun'" ./cmd/cli
     go build -trimpath -buildvcs=false -o homerun-root-linux-$GOARCH ./cmd/root
   done; shasum -a 256 homerun-*linux-*
   ```

   Some Linux systems have `sha256sum` in place of `shasum -a 256`. You see four checksums. Each must be in the list, beside the file of that name.

2. On the signing computer, sign without building.

   ```sh
   ~/homerun-signing/sign.sh sign ~/homerun list-1 --no-rebuild
   ```

   You see `NOT CHECKED`. If you skip the comparison in step 1, you trust the builder, where jobs or agents may run, to have built the program from that commit.

## When sign.sh changes

`sign` tells you with a NOTE if the script in the repo is not the same as your copy. Your copy goes on working, so there is no hurry. A change that you did not expect is a reason to stop. This script runs beside your signer, so read every line that differs before you take it:

1. ```sh
   git -C ~/homerun fetch origin
   git -C ~/homerun cat-file blob refs/remotes/origin/main:release/sign.sh > ~/sign-new.sh
   diff ~/homerun-signing/sign.sh ~/sign-new.sh | cat -v
   ```

   You see the lines that go (`<`) and that come (`>`).

2. ```sh
   cat ~/sign-new.sh > ~/homerun-signing/sign.sh && rm ~/sign-new.sh
   ```

   The NOTE is gone the next time. The spare on a stick keeps its own copy, which goes on working. Change that one only after you have unpacked it.

## If a signer is lost or stolen

**Lost, or the passphrase is forgotten.** Without a spare, go to *All lost* below. Otherwise [unpack the spare](#add-a-spare) into `~/homerun-spare` and sign with it from now on: machines take that already. The first time, `sign` cannot show what is new, because that folder has signed nothing before. Compare with `last.json` in the first folder, if you still have it. Then replace the lost one. If it is the spare that is lost, [make another](#add-a-spare) under a new name, and in step 4 there also delete the line of the old one.

1. Make a new signer in a folder with another name, with the script of the signer that you still have, never with the one in the repo.

   ```sh
   ~/homerun-spare/sign.sh create ~/homerun-signing-2
   ```

   **If you have no other signer**, there is only the script in the repo. Look on GitHub at the last changes of `release/sign.sh`, and then use that one: `release/sign.sh create ~/homerun-signing-2`.

2. Get the newest source, and show the public lines that shall count: the new one, and that of the spare if you have one.

   ```sh
   cd ~/homerun && git switch main && git pull --ff-only
   cat ~/homerun-signing-2/signer-line.txt
   cat ~/homerun-spare/signer-line.txt     # only with a spare
   ```

   Open `internal/release/signers.txt` in an editor. Below the lines with `#`, leave exactly these: two with a spare, one without. So the lost one is gone, in case somebody finds it. Put the same lines into `signers=` in `docs/install.sh`. Then look at the change with `git diff`.

   You see in both files the lost one with a `-` and the new one with a `+`. Anything else: stop.

3. Send it to GitHub.

   ```sh
   git commit -am "Replace a signer" && git push
   ```

4. Make a release of the program, signed with the folder that you still have. The new signer counts on a machine once it has that release.

**Stolen, or you are not sure.** The passphrase only gives you some time. The thief also needs a way to push to this repo. Do all of this today:

1. On GitHub, under **Settings**, take away what the computer could use. If it was stolen, all of this:

   - **Applications > Authorized OAuth Apps > GitHub CLI > ... > Revoke.** This signs out `gh` on all your computers, so sign in again on the others. The machines that run jobs have tokens of their own and go on.
   - **Sessions:** end those of that computer. If a browser there knew your password, change it.
   - **Developer settings > Personal access tokens** and **SSH and GPG keys**: those that were on it, and all that you do not know.

   Then look at the last commits on main.

   `release/index.json` there must be the list that you signed last, which is also in `last.json` in your signing folder. If it is not, put that one and its signature back.

2. On every machine, turn updates off.

   ```sh
   homerun config updates off
   ```

3. Replace the stolen signer, as in steps 1 to 3 for a lost one just above. Do it on another computer if somebody may have used yours.

4. On every machine, when you have looked at the newest commits:

   ```sh
   homerun update --source && homerun config updates auto
   ```

   The new version forgets everything that the stolen signer put on its list. If it says that the source folder is gone, run `./install` in a fresh clone instead.

Machines that you cannot reach get the new version as a normal release, signed with the spare folder. Without a spare, they cannot be helped from here. Until they have it, they still trust the stolen signer. **If they refuse your list as an old one**, the thief has given them lists with higher numbers. One list can raise the number by 1000 at most, so yours can overtake it: set `"number"` in `release/index.json` up to 1000 higher before you push the list branch. `sign` allows the same 1000 per list, so more than that takes several lists. If your number is above 1000 after that, also write it into `firstNumber` in `internal/update/update.go` and `first_number` in `release/sign.sh`, push, and take the new `sign.sh`: without that, machines and signing folders that remember no list refuse yours.

**All lost**, such as the only one. Follow steps 1 to 3 for a lost one, without a spare, and run `homerun update --source` on every machine. Then make a release with the new signer, and [add a spare](#add-a-spare). Nothing else can help, because the machines trust nobody else.

If a machine installed something that you did not sign off, updates cannot repair it: whoever wrote it had your account there. Set that machine up anew and change its GitHub token.

## What this does not protect from

- **What you sign.** The list shows commits, and only you can judge them.
- **The computer that builds the VM image.** `sign` compares the program with its source, but not the image, which is too large to build again. The checksum that you sign is the one that the builder gives. So whoever controls the machine that builds, where jobs or agents may run, too, decides what is in the image, and could read the code and secrets of every job on every machine that takes it.
- **`./install` and `homerun update --source`.** They build what is in the repo, without a signature. Once releases are on, plain `homerun update` never does that by itself. A machine for which nothing is published, such as a Mac, therefore needs `--source` each time. The first clone has to be trusted, too.
- **A machine whose clock is wrong.** It could take a list after its 60 days.
- **A machine that has lost what it remembers.** The number of the last list is in its state folder and in its settings folder. If both are lost, it could take a list that you signed earlier, but never a version older than the one installed.
- **Your account on a machine.** Whoever controls it needs no update to change the program. See [network-block.md](network-block.md#what-root-trusts).

## How it works

`release/index.json` holds the version, commit, platform, size and SHA-256 of every program, root helper and VM image. `release/index.json.sig` is a signature over its exact bytes, in OpenSSH's format with Ed25519 (`ssh-keygen -Y sign`, namespace `homerun-index-v1`). `internal/release/signing.go` checks it with Go's standard library before it reads anything in the list. A machine also refuses:

| | |
|---|---|
| An older list than it has seen | Every list has a number that goes up, and each machine remembers the last |
| A number more than 1000 above the last, or above 1000 for the first list | A stolen signer could otherwise use up all numbers, and yours would look old for ever |
| A list after its 60 days | New versions may have been kept from it |
| Files of another release | Every file is compared with the list before it is opened or run |
| A version older than the installed one | By date of the commit and of the image |

A machine that no longer trusts the last signer counts from 0 again. So keep your numbers below 1000, which is enough for 80 years of monthly lists. If you had to go higher, `firstNumber` says from where a machine without a list counts.

`docs/install.sh`, the script of the quick start, has a copy of the lines in `signers.txt`; `go test ./release` fails if they differ.

Without a line in `signers.txt`, or with a damaged one, nothing is ever taken, whatever `Open` says.
