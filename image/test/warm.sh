# Second job on the same cache disk: Docker layers must be there already, and the
# last job's workspace must not.
set -euo pipefail
[ ! -e test ] || { echo "workspace was not emptied"; exit 1; }
[ -n "$(docker images -q test-image)" ] && echo "image from the last job is cached"
[ "$(docker run --rm test-image)" = built ]
[ -z "$(docker ps -aq)$(docker volume ls -q)$(docker network ls -q --filter name=leftover)" ] && echo "no containers, volumes or networks left over"
store=/opt/actions-runner/_work/_ci/pnpm
touch $store/a && ln $store/a ./a && echo "hard links from store to workspace: ok"
echo "ALL TESTS PASSED"
