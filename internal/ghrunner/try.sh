# Runs in a VM that has the new runner's disk: whether it starts at all, before a
# job depends on it. Needs $version. Signing in to GitHub is what this cannot try.
set -euo pipefail
cd /opt/actions-runner
[ "$(stat -f -c %T run.sh)" = overlayfs ] && grep -q ' /run/ci-runners/runner erofs ro' /proc/mounts
[ "$(bin/Runner.Listener --version)" = "$version" ]
bash -n run.sh
bash -n run-helper.sh.template
[ -x bin/Runner.Worker ]
if ldd bin/*.so bin/Runner.Listener bin/Runner.Worker 2>/dev/null | grep -v lttng-ust | grep 'not found'; then exit 1; fi
ls externals/node*/bin/node > /dev/null
for node in externals/node*/bin/node; do
  case $node in *alpine*) ;; *) "$node" --version ;; esac
done
touch written && rm written # it writes its settings here
[ -w _work ]
echo "works $version"
