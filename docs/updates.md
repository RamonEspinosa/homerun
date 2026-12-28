# Updates and recovery

On Linux, a machine keeps `homerun` current by itself, and also the VM image, if a newer one is published for its kind: the signed list names the kinds, `x86_64` for Intel and AMD and `arm64` for ARM. There is no schedule. GitHub's runner, the only part that must stay current, [comes from GitHub instead](runner-updates.md), and `homerun status` warns if that does not work. A machine takes only what is on a list that the owner of this project, its maintainer, has [signed](signing.md).

**Turn it off** with `homerun config updates off`. `homerun update` does the same by hand at any time.

- **A program from before releases were on** (`status` says `Updates off, whatever the setting says`) takes none. Run `homerun update --source` once.
- **Jobs need none of this.** Without a new version of `homerun`, also if the list has expired, they run on, and `status` only mentions it.
- **For a Mac nothing is published.** Use `homerun update --source` and `homerun setup --refresh-images`.

`homerun status` shows what is installed, what waits and what went wrong.

## What is published, and what makes it right

Files are in releases of this repo. What is current, with the SHA-256 of every file, is in `release/index.json` on the default branch, and the owner [signs](signing.md) that list on another computer.

- **A stolen or changed release is refused**: its files no longer match the index.
- **A version never changes.** A machine remembers what a version was when it first saw it, and refuses another one under the same name.
- **Only newer versions are taken**, by date of the commit and of the image.
- **Whoever can push cannot change what machines install.** A list without the owner's signature, with an older number than one seen before, or after its 60 days is refused, and `homerun status` says why. Such a person can still keep updates away, and what `homerun update --source` and `./install` build is not signed. So protect the branch if your plan allows it, and turn on immutable releases.

## How a switch goes

1. The service looks 5 minutes after it starts and then about every 6 hours.
2. It downloads into its own folder. An interrupted download continues. The image is about 500 MB; while jobs run on a small disk, it waits, because they may need the space.
3. The new program is started once to ask whether it runs here, can read the settings and fits the parts installed for root.
4. When no job runs, the service holds back new jobs, puts the new files in place, and restarts. Waiting jobs stay in GitHub's queue. After a day without such a moment, it holds back new jobs until the running ones are done. A running job is never ended.
5. The new version must open the gate: the network check in a VM has to pass. No job runs before that.
6. If it does not within 15 minutes of having internet, or finds a hole, or starts more than 3 times without getting there, the version before is put back. The failed one is not tried again, except by `homerun update`.

VMs keep the image they started with, because they hold links to its files.

**Caches.** Saving a job's cache can go on for a minute or more after the job. A switch waits for that, and for GitHub's word on whether the cache may be kept, which can take up to 15 minutes. New jobs start meanwhile, unless the update has waited for a day or a person asked for it. The image is not downloaded during that time either. If there is no space for it, the least recently used caches are deleted. Caches outlive a change of the image: if the new Docker cannot start with the old data, the VM deletes that data and the job goes on. Restarting the service in another way, such as with `./install`, waits only for what is being written; a cache that is not decided yet is not kept.

## Root

**An automatic update never changes anything that belongs to root, and never asks for it.** The service has no root rights. Firecracker, its jailer, the root helper, the firewall rules and the systemd units stay as `setup` installed them.

| The new version | What happens |
|---|---|
| Works with the installed root parts | It is installed by itself. If its own copy of the root parts differs, `status` says that `homerun setup` would bring them up to date. If the installed parts lack a fix for a security problem, `status` names the problem, which stays until you run `homerun setup` |
| Needs another root helper or Firecracker | It waits. `status` says so and why. `homerun update` then names the commit, asks, and runs `sudo`. The image still updates by itself if it fits |

What this does not prevent: `sudo` runs a program from your own account ([network-block.md](network-block.md#what-root-trusts)). A bad version that got through as an automatic update has your account's rights, and would get root **the next time you type your password for `homerun`**. That is not silent, but it can look normal. If you did not expect a question for your password, do not answer it. Such a version must have been [signed by the owner](signing.md). Turning updates off removes this path.

## The credential

The machine's own credential also downloads updates. **From a public repo it needs no permission for that:** GitHub says that every token can read all [public repos](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/managing-your-personal-access-tokens). So do not add this repo to your token: with it, the token could change the repo's settings, if the repo is yours. With a GitHub App, this is not tested.

- **If your updates come from a private copy of this repo,** the credential needs `Contents: read` and must include that copy. A token's permissions apply to every repo in it, so it then also gets `Administration: write` on the copy. To avoid that, store a second token with only `Contents: read`: `homerun login --updates`.
- **If GitHub refuses the credential,** such as after its last day, updates from a public repo go on without it. No jobs come until you run `homerun login`.
- **Without access**, jobs run as before, and `status` says that no updates arrive. `homerun update --source` gets a newer version.

`./install` needs none: it always builds the program from the source in the folder, for which it gets Go by itself. The [script for the quick start](install.sh) needs none either. It takes only the published program, and checks the signature with `ssh-keygen`, the age of the list and the SHA-256. It cannot know the number of a list that this machine saw before, so it leaves an installed program alone; `homerun update` checks that, too.

That script is served by Netlify from `docs/` on the default branch, so a push there changes it at once. Whoever controls the Netlify account can change it, too. GitHub Pages serves the same folder at the address of before. It carries the line of `internal/release/signers.txt`; a test fails if they differ.

A program built from changed or unpublished source is never replaced automatically.

`homerun update` builds source only with `--source`. If it finds no list, or the list has nothing for this kind of machine, it says so and changes nothing.

## Publishing

`release/publish.sh` builds, checks and shows everything without publishing. With `--publish` it uploads the releases and changes `release/index.json`. **Machines take nothing until you have [signed that file](signing.md#make-a-release) on another computer and pushed it.**

```sh
image/build.sh --without-runner && image/test/run.sh && python3 -I image/sources.py collect
mise exec -- release/publish.sh --image arm64,x86_64 --program v0.1.0
```

The image for the other kind of machine is [built and tested there](../image/README.md#an-image-for-both-kinds-of-machines), and copied here before the second line.

**A list has one version of the image, for all kinds of machines that it names.** Each machine takes only the one of its own kind. If the list has none for it, the machine keeps its image, also one that was built on it, and `homerun status` does not complain. An image that you built is replaced once a newer version for its kind is on the list.

Machines [get GitHub's runner by themselves](runner-updates.md), so there is no need to publish often. A list is valid for 60 days; after that, machines take nothing from it and go on with what they have.

A version is only taken back if it still starts far enough to notice. So a change must not break the first lines of `service`, and must not write files that the version before cannot read. That includes a new setting, such as `runner_updates off`: the version before refuses settings that it does not know, so teach it to ignore the new one in a release of its own first. Or keep it in a file of its own, as `public.json` does: a version that does not know that file refuses public repos.

To test all of it with real programs: `go test -tags process -run TestRealProcesses -v ./release`.

## After a restart or a power cut

| What can be wrong | What happens |
|---|---|
| Network not up yet | The service asks for GitHub every 15 seconds and checks the block after that. Before, a failed check waited 5 minutes |
| Wrong clock (a Raspberry Pi has no battery for it) | The service compares it with GitHub's. If it is more than 5 minutes off, no job starts until the system has corrected it |
| VMs of before | None survive. Their folders and records are removed, whatever the clock says |
| Runners still signed up at GitHub | Removed when the service signs in, also those it had no time to note. GitHub refuses while it takes a lost job for running, so it is tried again every 15 minutes |
| The interrupted job | It is lost. GitHub should fail it after some minutes; if it keeps showing it as running, cancel the run there |
| Half-written files | Nothing reads them. They are deleted a minute after the start |
| The list of registrations is damaged | It is put aside and starts anew |
| An update cut short | The version before is put back, and the switch repeated later |
