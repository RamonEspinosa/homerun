#!/usr/bin/env bash
# Tries Android tests on a device in a VM: image/test/android.sh [redroid image]
# It runs the very step of docs/android.md, then the sample app's test. Only on
# x86_64. Needs the output of image/build.sh, 8 GiB of memory, 10 GiB of disk and
# about 5 minutes. The SDK and Gradle stay in the build folder for the next try.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=${HOMERUN_BUILD_DIR:-$HOME/.cache/homerun-build}
step=$(sed -n '/- name: Start an Android device/,/- run:/p' "$here/../../docs/android.md" | sed '1,2d;$d;s/^ \{10\}//')
[[ $step == *"docker run"* ]] || { echo "docs/android.md has no such step"; exit 1; }
[ -z "${1:-}" ] || step=$(sed "s|redroid/redroid:[^ ]*|$1|" <<< "$step")
export VM_RUN_DIR
VM_RUN_DIR=$(mktemp -d "$work/test.XXXXXX")
trap 'rm -rf "$VM_RUN_DIR"' EXIT
[ -f "$work/android-cache.img" ] || truncate -s 24G "$work/android-cache.img"
{
  echo "base64 -d <<'TAR' | tar -xz"
  tar -C "$here/../../internal/livetest" -czf - android | base64
  printf 'TAR\ncat > step.sh <<'"'STEP'"'\n%s\nSTEP\n' "$step"
  cat <<'JOB'
set -euo pipefail
trap 'echo "FAILED at line $LINENO"; docker exec android logcat -d -t 60 || true' ERR
sudo apt-get -qq update && sudo apt-get -qq install -y openjdk-21-jdk-headless unzip > /dev/null 2>&1
tools=$ANDROID_HOME/cmdline-tools/latest gradle=$GRADLE_USER_HOME/first-x86/gradle-9.6.0/bin/gradle
export PATH=$PATH:$ANDROID_HOME/platform-tools
if [ ! -x "$ANDROID_HOME/platform-tools/adb" ]; then
  mkdir -p "$ANDROID_HOME/cmdline-tools"
  curl -fsSLo /tmp/tools.zip https://dl.google.com/android/repository/commandlinetools-linux-13114758_latest.zip
  unzip -q /tmp/tools.zip -d /tmp && mv /tmp/cmdline-tools "$tools"
  (yes || true) | "$tools/bin/sdkmanager" --licenses > /dev/null
  "$tools/bin/sdkmanager" "platforms;android-36" "build-tools;36.0.0" platform-tools > /dev/null
fi
if [ ! -x "$gradle" ]; then
  curl -fsSLo /tmp/gradle.zip https://services.gradle.org/distributions/gradle-9.6.0-bin.zip
  echo "bbaeb2fef8710818cf0e261201dab964c572f92b942812df0c3620d62a529a01  /tmp/gradle.zip" | sha256sum -c
  mkdir -p "$GRADLE_USER_HOME/first-x86" && unzip -q /tmp/gradle.zip -d "$GRADLE_USER_HOME/first-x86"
fi
start=$(date +%s)
bash -e step.sh # as GitHub's runner does
echo "RESULT device $(($(date +%s) - start)) s, Android $(adb -s 127.0.0.1:6555 shell getprop ro.build.version.release)"
start=$(date +%s)
(cd android && "$gradle" --no-daemon --console plain -q connectedDebugAndroidTest)
grep -ho 'tests="1" failures="0" errors="0" skipped="0"' android/app/build/outputs/androidTest-results/connected/debug/*.xml
echo "RESULT test $(($(date +%s) - start)) s"
echo "DEVICE TEST PASSED"
JOB
} > "$VM_RUN_DIR/job.sh"
python3 "$here/../vm.py" --tools "$work/tools" --cpus 4 --memory 8192 run --image "$work/out/x86_64" \
  --scratch-gib 16 --cache "$work/android-cache.img" --console "$work/console-android.log" --script "$VM_RUN_DIR/job.sh"
