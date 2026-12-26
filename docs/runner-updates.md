# How GitHub's runner stays current

A machine gets its VM image once. Only one thing for its jobs goes bad: **GitHub's runner. GitHub gives no jobs to one 63 days after a newer one came out,** or sooner after a critical security update. So `homerun` replaces the runner by itself, without a new image, without `sudo`, and without its maintainer.

It does not depend on anything else: it goes on with `homerun config updates off`, when the signed list of releases has expired, when no version of `homerun` was released for years, and for a program built from source.

`homerun status` shows the version and when GitHub was last asked. `homerun config runner_updates off` stops it, also while a new runner is made or tried. Then the runner stays as it is, and this machine gets no more jobs about two months after GitHub's next version.

## What happens

1. The service asks GitHub about every 12 hours for the newest release of [actions/runner](https://github.com/actions/runner/releases). That is public, so it sends no credential.
2. It takes a release once it is **3 days old**: GitHub withdraws a bad one by then. If GitHub refuses the present runner as too old, it does not wait.
3. When no job runs, it downloads the archive (about 140 MB), and a VM without any job turns it into a read-only disk of about 150 MB. A VM that only waits for the next job gives way if its memory is needed, and so does this work if a job then comes. After a day without a free moment it goes on beside a job, if there is enough memory.
4. A second VM starts the new runner's programs. If they do not work there, no job ever gets it.
5. Then the new runner gets jobs, **one at a time**, until one has passed with it. From then on all jobs get it, and the old one is deleted, not earlier.
6. **One rule decides whose turn it is until then.** After 3 runners of a version in a row that brought no job that passed, for whatever reason, the other version gets the next jobs. The new one is tried again after a week, or as soon as the old one has brought nothing 3 times in a row.

So about 3 jobs in a row get a runner that is dead, whichever it is. It can be a few more: a runner counts a minute after it is gone, when GitHub had time to report its job, and jobs that begin until then still get the same version. A test of the rule itself goes through all outcomes of 14 jobs that come one after the other, from every starting point.

On a laptop, steps 3 and 4 took 70 seconds. A slow machine needs some minutes.

| What can go wrong | What happens |
|---|---|
| No internet, or GitHub does not answer | The present runner goes on. It asks again every hour. After 2 weeks without an answer, `status` warns |
| The disk is nearly full | Nothing is downloaded, and it tries again every hour. It needs about 400 MB more than what always stays free, and 2 GB for the VM while it works |
| A newer runner cannot be made or used, for whatever reason | After 2 weeks, `status` warns and says why |
| GitHub withdraws a version that is in use here | No new job gets it once GitHub no longer has it. Jobs get the image's runner, or [the first one](#the-first-runner) again, until the newest one is ready, which is fetched at once. If the image's is refused as too old, they wait for that at GitHub |
| The service ends in the middle | What was half done is deleted, and it starts again |
| The disk with the runner is damaged | Its checksum shows that. Jobs get the one before, or the image's, and it is fetched again |
| GitHub refuses the runner as too old | GitHub is asked about a minute later, then every 10 minutes. The newer runner is still tried in a VM and with one job first. The other jobs wait at GitHub meanwhile |
| A newer image brings a newer runner | That one is used |

What counts as "brought nothing": the runner did not start, was refused, took no job until it was removed, or its job failed or was canceled. That can be the job's own fault, or nobody's. Then a switch does no harm, because both versions work.

- **A repo whose jobs always fail** can keep a new runner from being accepted, if no other job passes in its 3 tries. It gets 3 more each week. If GitHub refuses the old one meanwhile, that one brings nothing either, and the new one has its turn.
- **With `dispatch polling`,** GitHub does not report every short job. One that passed without a word counts as nothing. The rule is the same, only a refusal does not make it hurry.

## The first runner

An image that you build has a runner inside, and jobs start with that one. **The published image has none**, because a part of the runner is not open source, and `homerun` does not pass it on. So `homerun setup` gets it from GitHub before the first job:

1. The image names a version, its size and its SHA-256. All of that is in the [signed](signing.md) list of releases. A file that differs is deleted, and nothing of it is unpacked or run.
2. Once the network block has passed its check, a VM makes a disk of it, and a second VM starts its programs: steps 3 and 4 above.
3. Only then does the machine sign up for jobs. From here on, the runner is replaced like any other.

| What can go wrong | What happens |
|---|---|
| No internet, a download that stalls for a minute, or GitHub refuses it for now | `setup` says why, and leaves the rest installed. The service tries again every 5 minutes, and takes no jobs until then. The download goes on where it ended, so a slow line gets it in several tries |
| The file has another checksum, its programs do not start, or something else fails after the download | The same, but it tries again every hour. A file with the right checksum is kept until then, and not downloaded again |
| Not enough memory or disk for the VM | The same, every 5 minutes. Nothing is downloaded |
| GitHub does not have that version any more | The newest one is used, with the checksum that GitHub names and once it is 3 days old, as for every newer runner |
| The disk with the only runner is damaged, or GitHub withdraws a newer one | Jobs wait until the one that the image names is here again, usually some minutes |

While the service gets the first runner, it goes on with the rest: `homerun status` says what jobs wait for, and settings are read.

**When a machine updates its image by itself,** it gets the runner for the new image first, in VMs of that image, when no job runs or after a day beside one. Jobs go on with the present image, and nothing is switched before that runner is here. If it cannot be had, the machine tries again every hour, and does not download the image again. If the file has a wrong checksum or its programs do not start, that version of the image is given up; `homerun update` tries it again. `homerun status` shows all of that.

A new image that names a newer runner than the one in use brings that one, too, without holding jobs back. If it cannot be had, the one before stays. A first runner that GitHub withdraws stays until a newer one is ready.

It is not an update, so `runner_updates off` does not stop it. The download needs no sign-in, and does not count toward GitHub's limit for its API.

## Trust

Before, the maintainer of this project chose the runner and its checksum. Now GitHub's release page does, except for [the first runner](#the-first-runner) of a published image. The archive comes over TLS from `github.com/actions/runner` and must have the SHA-256 that GitHub's API names.

- **What that protects from:** a damaged or exchanged download. It does not protect from somebody who controls the `actions/runner` repo, or GitHub.
- **What such a person could do:** read the code and secrets of each job that runs here, as in every other self-hosted runner in the world that updates itself, which is GitHub's default. GitHub can do that anyway: it sends the runner its jobs and secrets. The 3 days are there for the case that somebody else gets in and is noticed.
- **What they could not do:** leave the VM more easily than any job can. Nothing of the archive is unpacked or run on this machine, only in VMs behind the network block. This machine never mounts the disk that comes out.
- **A job cannot change the runner of the next one.** The disk is read-only for the VM, belongs to another user, and its checksum is looked at before each VM. A job can claim that GitHub refused its runner, but that counts only if GitHub reports no job for that runner within a minute. If that report is late, the claim makes `homerun` fetch the newest runner without waiting 3 days. It is still tried in a VM and with one job first. A job that fails on purpose can delay a new runner by a week at a time, but not once GitHub refuses the old one.

## Why not let the runner update itself

It can, but every VM starts afresh. Between a release and the next image, each single job would first download 140 MB and restart its runner. Nothing would try a new version before jobs depend on it, there would be no way back, and a runner that is much too old may not even get that far.

## An image from before

An image can take another runner if its guest has the feature `runner_disk` ([contract](vm-contract.md)). Images up to 2026.12.24.1 cannot. They work as before, and `status` asks for one more build when they are over 45 days old.

## Does an image never need replacing?

Not for jobs to run. But the rest of it stays as it was built: Ubuntu's packages, Docker, Node 24, `gh`, and the guest's kernel.

- **For this machine,** the wall is Firecracker and this machine's own kernel, and those are not in the image. An old guest kernel does not make it weaker: a job is root in its VM anyway.
- **For the jobs,** known holes in old tools stay open while they run, for example in `git` or Docker when a workflow handles something hostile. Workflows that install their own versions are not affected. Certificates of websites are checked with a list that also ages, over many years.

**Recommended: a new image about once a year,** or when a job needs something newer. Jobs run on if you do not.

## What else could stop a machine that nobody touches

Two years, seen from the code. "By itself" is what `homerun` does today.

| | By itself | Otherwise |
|---|---|---|
| **The GitHub token expires**, after a year at most with the link that `setup` gives | No. `status` warns 2 weeks before; GitHub also sends an email. **This is what stops an untouched machine first** | `homerun login`. A [GitHub App](https://docs.github.com/en/apps/creating-github-apps) has a key without an end; `homerun` supports that, but nobody has tried it for real. A token without an end would do, too, if you accept that a stolen one works for ever. `homerun` cannot renew a token: GitHub has no way to do that |
| GitHub's runner gets too old | Yes, as above | |
| The list of releases expires | Jobs run on, and `status` says so without a warning | |
| GitHub changes how runners register or get jobs | Only with a new version of `homerun` | Updates, if somebody still makes them |
| GitHub ends the version of its API that `homerun` asks for, 2022-11-28 | No. A newer one came in March 2026, and GitHub promises at least [24 months](https://docs.github.com/en/rest/about-the-rest-api/api-versions) after that, so until March 2028 | A new version of `homerun` |
| The disk fills up | Yes. Caches have a limit and go first, consoles and lists of jobs are capped, and a job that writes too much is ended. Other programs' files are theirs | |
| Certificates of GitHub, and the list that checks them | The list is Ubuntu's or Debian's, and comes with system updates | Keep automatic system updates on. Without them it still lasts for years |
| A new kernel of this machine and the old Firecracker | No. Firecracker is pinned and only changes with `homerun setup` | It rarely matters. If VMs stop starting, `status` says so |
| Pinned downloads disappear | Not needed any more: they are for `setup` and for building an image | A build after years can fail |
| The home's public address must be found out before jobs may run | Amazon, then Cloudflare. If both are gone for good, the network check fails and no job starts | A new version of `homerun` |
| Restarts, power cuts, sleep, another network | Yes, see [updates.md](updates.md#after-a-restart-or-a-power-cut) | |
