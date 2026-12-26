# Runs with bash inside the VM, as a job would. Only the last line means success.
# It downloads nothing but one page, so that no registry's limits can fail it.
set -euo pipefail
exec 2>&1
echo "== internet"
curl -fsS --retry 3 --max-time 30 -o /dev/null https://github.com
echo "== files and sudo"
dir=$(mktemp -d) && cd "$dir"
sudo -n true
head -c 50000000 /dev/zero > file && sync file && [ "$(stat -c %s file)" = 50000000 ] && rm file
echo "== compile, build an image, run a container"
printf '#include <stdio.h>\nint main(void) { return puts("hello from a container") < 0; }\n' > hello.c
gcc -static -o hello hello.c
printf 'FROM scratch\nCOPY hello /hello\nCMD ["/hello"]\n' > Dockerfile
docker build -q -t homerun-test . > /dev/null
[ "$(docker run --rm --network none homerun-test)" = "hello from a container" ]
echo "passed $token"
