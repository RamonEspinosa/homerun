# Runs with bash in the VM, as a job would. Only the last line means success. It
# downloads nothing but one page, so that no registry's limits can fail it.
set -euo pipefail
exec 2>&1 </dev/null
echo "== internet"
curl -fsS --retry 3 --max-time 30 -o /dev/null https://github.com
echo "== files and sudo"
dir=$(mktemp -d) && cd "$dir"
sudo -n true
[ -x ~/actions-runner/run.sh ]
printf '#include <stdio.h>\nint main(void) { return puts("hello") < 0; }\n' > hello.c
if [ "$(uname)" = Darwin ]; then
  echo "== Xcode"
  xcodebuild -version
  xcrun clang -o hello hello.c && [ "$(./hello)" = hello ]
  xcrun simctl list devices available
else
  echo "== compile, build an image, run a container"
  gcc -static -o hello hello.c
  printf 'FROM scratch\nCOPY hello /hello\nCMD ["/hello"]\n' > Dockerfile
  docker build -q -t homerun-test . > /dev/null
  [ "$(docker run --rm --network none homerun-test)" = hello ]
fi
echo "passed $token"
