# The cache disk arrives after the runner has filled its work folder. Runs on the
# disk of warm.sh, and pretends to be the runner.
set -euo pipefail
work=/opt/actions-runner/_work
[ ! -e /var/run/docker.sock ] || ! docker ps 2>/dev/null || { echo "Docker runs before its disk is there"; exit 1; }
mkdir -p $work/_actions/some/action $work/repo/repo
GITHUB_JOB=check GITHUB_WORKFLOW_REF=o/r/.github/workflows/ci.yml@refs/heads/main GITHUB_WORKSPACE=$work/repo/repo \
  /usr/lib/ci-runners/job-started.sh
[ -d $work/_actions/some/action ] && echo "the runner's own files are still there"
cd $work/repo/repo
[ -z "$(ls -A)" ] && echo "the workspace is empty"
[ -n "$(docker images -q test-image)" ] && echo "image from the first job is cached"
[ "$(docker run --rm test-image)" = built ]
[ -z "$(docker ps -aq)$(docker volume ls -q)" ] && echo "no containers or volumes left over"
touch $work/_ci/pnpm/b && ln $work/_ci/pnpm/b ./b && echo "hard links from store to workspace: ok"
[ "$(stat -c %U .)" = runner ]
dd if=/dev/zero of=big bs=1M count=200 conv=fsync 2>&1 | tail -n 1
echo "ALL TESTS PASSED"
