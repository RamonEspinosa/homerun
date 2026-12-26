# Jobs in a macOS VM

> Not tried on a real Mac yet; see [mac.md](mac.md).

## What the image needs

`macos_image` is `auto` by default: Cirrus Labs' image with Xcode for your version of macOS. It has Xcode with iOS simulators, Homebrew, fastlane, CocoaPods, Flutter, and the Android SDK for builds. An image of your own needs:

- Tart's guest agent, running as a user who is logged in on the VM's screen. Simulators need that session.
- `sudo` without a password for that user.
- The Xcode version your project needs. `setup` installs GitHub's runner itself.

The VM is thrown away, so a job may change anything in it.

## Example: test an iOS app, then release it

```yaml
name: iOS
on:
  push:
  pull_request:

jobs:
  test:
    runs-on: ${{ vars.CI_RUNNER_MACOS || 'macos-latest' }}
    timeout-minutes: 45
    steps:
      - uses: actions/checkout@v6
      - run: xcodebuild -version
      - name: Test in the simulator
        run: |
          # The first iPhone the image has, so that a new image does not break this.
          device=$(xcrun simctl list devices available | grep -m1 iPhone | grep -oE '[0-9A-F-]{36}')
          xcrun simctl boot "$device" || true
          xcrun simctl bootstatus "$device"
          xcodebuild test -scheme App -destination "id=$device" CODE_SIGNING_ALLOWED=NO

  release:
    if: github.ref == 'refs/heads/main'
    needs: test
    runs-on: ${{ vars.CI_RUNNER_MACOS || 'macos-latest' }}
    environment: release
    timeout-minutes: 60
    steps:
      - uses: actions/checkout@v6
      - run: fastlane release
        env:
          MATCH_PASSWORD: ${{ secrets.MATCH_PASSWORD }}
          MATCH_GIT_BASIC_AUTHORIZATION: ${{ secrets.MATCH_GIT_BASIC_AUTHORIZATION }}
```

with this in the project's `Fastfile`:

```ruby
lane :release do
  setup_ci # a keychain of its own for this job
  match(type: "appstore", readonly: true)
  build_app(scheme: "App")
end
```

## Signing

Signing works as on GitHub's own runners. What it needs comes from GitHub's secrets with each job. Nothing of it belongs on the Mac or in the image.

- **With fastlane match**, as above, the signing files lie encrypted in a private repo. The job gets the password and read access to that repo.
- **Without it**, store the certificate and the profile themselves as secrets. GitHub describes the steps: [Installing an Apple certificate on macOS runners](https://docs.github.com/en/actions/how-tos/deploy/deploy-to-third-party-platforms/sign-xcode-applications).

Put the secrets in an environment, here `release`, that only the main branch may use. Then a pull request cannot read them. The VM, with its keychain, is deleted after the job.

## Android

Builds and unit tests work here, but try a Linux job first: it starts faster and does not take one of the two macOS places. The Linux image has no Android SDK, so the workflow must install it. Google makes its build tools for Linux for Intel processors only. If a build fails on ARM Linux because of that, use the macOS image.

**Tests in the Android emulator are not supported.** The emulator needs a VM inside the VM. Use GitHub's runners for those.

## If something fails

- **The simulator takes long to start.** The first start in a fresh VM takes minutes; `simctl bootstatus` waits for it.
- **A server in your home network cannot be reached.** That is on purpose.
- **`simctl` finds no iPhone.** The image has no simulator for your Xcode version; choose another `macos_image`.
