# Android builds on Linux

The example below passed on an [x86 laptop](install.md) with Ubuntu 24.04 on 2026-12-24: 200 s the first time, 68 s with its cache. No larger app has been tried. Decided on 2026-12-24.

| Question | Decision |
|---|---|
| Where | x86 only. Google's Linux build tools are x86 programs, so a Raspberry Pi is no place for Android builds. |
| JDK | From `actions/setup-java`, as on GitHub, with `verify-signature: true`. The example takes Microsoft's build. Version 17 or later for current Android Gradle plugins. |
| Android SDK | From `android-actions/setup-android`, **not in the VM image**. |
| Kept between jobs | The JDK, the SDK (`ANDROID_HOME`) and Gradle's files (`GRADLE_USER_HOME`), on the job's cache disk. |
| Per job | 4 CPUs, 8 GB memory. |
| Tests on a device | Experimental, in a container; Google's emulator does not work. [See below](#tests-on-a-device). |

The steps that were tried, for a project with a Gradle wrapper. The one difference: the trial's small app has no wrapper, so it used Gradle 9.6.0 directly. Compare the commits with the actions' own pages before you take them.

```yaml
jobs:
  android:
    runs-on: ${{ vars.CI_RUNNER || 'ubuntu-latest' }}
    steps:
      - uses: actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803 # v6
      - uses: actions/setup-java@b6effb05e454b25005698d916606bdc6ffcbf961 # v5
        with:
          distribution: microsoft
          java-version: "17"
          verify-signature: true
      - uses: android-actions/setup-android@be39fa834029ff78f1a44aa3bb0819b8fc2bd8fd # v4.0.4
        with:
          packages: platforms;android-36 build-tools;36.0.0
      - run: ./gradlew --no-daemon assembleDebug testDebugUnitTest
```

**Why the SDK is not in the image.** Its [licence](https://developer.android.com/studio/terms) forbids passing it on (3.4), and the image may be published one day. Projects also need different versions: GitHub's image carries more than a dozen platforms, where a project uses one. The first job downloads what it needs, later ones find it.

**The caches need an image from 2026.12.24.1 on.** With an older one, builds work, but download the SDK and Gradle's files each time.

## Memory and disk

```sh
homerun config job_cpus 4
homerun config job_memory_mb 8192
```

- This holds for all jobs of the machine. To give it to the Android jobs only, use [a size of its own](guide.md#a-size-of-its-own-for-some-jobs) instead. 8 GB is what GitHub gives private repos. Gradle itself uses 512 MB unless `org.gradle.jvmargs` says otherwise, but Android projects usually set 2 to 4 GB, and Kotlin's compiler and the tests run beside it. A machine with 16 GB then runs one job at a time.
- A job has up to 16 GB for its files.
- All caches together get a tenth of the machine's disk, and one job at most two thirds of that, up to 20 GB. If a job leaves more, its cache is not updated, and a later run starts a new one. So a 100 GB disk leaves one job about 6.6 GB, enough for an SDK platform and Gradle's files. Projects with the NDK need a disk of 150 GB or more.

## Tests on a device

**Experimental, new in image 2026.12.25.1.** The job starts Android in a container, and `connectedDebugAndroidTest` finds it as a device.

**The Android image controls the whole VM of its job.** It comes from [redroid](https://github.com/remote-android/redroid-doc), a small outside project, and needs `--privileged`. So it could read everything that this job has: its secrets, your code and the job's GitHub token. On the default branch it could also change the job's cache, which later runs of the job and pull requests read. It cannot leave the VM more easily than any other job. `homerun` neither ships nor checks these images. The checksum pins what was tried; it does not say that it is safe.

**So give it a job of its own that has nothing to steal:** no secrets, `permissions: contents: read`, and `persist-credentials: false`, as here. Do not sign, publish or deploy in this job, nor use what it builds for a release.

```yaml
  android-device:
    runs-on: ${{ vars.CI_RUNNER || 'ubuntu-latest' }}
    permissions:
      contents: read
    steps:
      - uses: actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803 # v6
        with:
          persist-credentials: false
      - uses: actions/setup-java@b6effb05e454b25005698d916606bdc6ffcbf961 # v5
        with:
          distribution: microsoft
          java-version: "17"
          verify-signature: true
      - uses: android-actions/setup-android@be39fa834029ff78f1a44aa3bb0819b8fc2bd8fd # v4.0.4
        with:
          packages: platforms;android-36 build-tools;36.0.0 platform-tools
      - name: Start an Android device
        run: |
          docker run -d --privileged --name android -p 127.0.0.1:6555:5555 \
            redroid/redroid:14.0.0_64only-240527@sha256:68ae34dfbdb1000687d89691f12b9e17daa1b5c3ce528ada7e9d007090daab86 \
            androidboot.use_memfd=1 androidboot.redroid_gpu_mode=guest
          timeout 180 bash -c 'until adb connect 127.0.0.1:6555 && [ "$(timeout 5 adb -s 127.0.0.1:6555 shell getprop sys.boot_completed)" = 1 ]; do sleep 1; done' > /dev/null
      - run: ./gradlew --no-daemon connectedDebugAndroidTest
```

For Android 15, take `redroid/redroid:15.0.0_64only-250627@sha256:58e548d78c4854f032912757dc0782d7a86b9d602ffc10b2f09fb9e86731adf3`. If the device does not start, `docker logs android` and `docker exec android logcat -d` say more.

- **Tried** on an x86 laptop with 4 CPUs and 8 GB: a tiny app with one Espresso test. The device started in about 20 s. The image is about 700 MB and stays in the job's cache.
- **Only on Intel and AMD machines,** as all Android builds here. Android 16 did not start.
- **The Android 14 image is from May 2024,** so it lacks later fixes.
- **No Google Play services.** Camera, sensors, heavy graphics and apps built only for ARM were not tried. Everything is drawn without a graphics card.
- **Before a release, test on Firebase or a real phone.** This device is not one that your users have.

### Other ways

1. **Tests that need no device** (JUnit, Robolectric) run in the normal job. Move as much as possible there.
2. **Firebase Test Lab:** the job builds the app and Google runs the tests on virtual or real devices. A [free daily amount](https://firebase.google.com/docs/test-lab/usage-quotas-pricing) is included. It needs a Google Cloud credential as a GitHub secret.
3. **GitHub's own runner for that one job.** It can run Google's emulator, and uses up included usage.

### Why not Google's emulator

It needs KVM [on Linux](https://developer.android.com/studio/run/emulator-acceleration), here inside the job's VM. Firecracker does not pass that on:

- Its developers call it [outside the project's scope](https://github.com/firecracker-microvm/firecracker/issues/1721), and do not consider VMs inside such a VM isolated from each other.
- Its [guide for hosts](https://github.com/firecracker-microvm/firecracker/blob/v1.19.0/docs/prod-host-setup.md) says to turn nested virtualization off, to give attackers less to work with. Jobs here are other people's code.

Without KVM the emulator translates every instruction. In a job's VM it took 17 minutes to start.
