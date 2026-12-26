# Acceptance test, run inside a VM as the runner user: build a Docker image, run
# a Compose project, run a service container, and x86 emulation.
set -euo pipefail
step() { echo "=== $1 (${SECONDS}s)"; }
mkdir -p test && cd test

step "environment"
uname -srm; . /etc/os-release; echo "$PRETTY_NAME, page size $(getconf PAGESIZE)"
id; sudo -n true
docker version --format 'docker client {{.Client.Version}} server {{.Server.Version}}'
docker compose version; docker buildx version
docker info --format 'storage {{.Driver}}, cgroup v{{.CgroupVersion}}, {{.CgroupDriver}}'
node --version; npm --version; python3 --version; gcc --version | head -n 1; git --version; gh --version | head -n 1; yq --version
/opt/actions-runner/bin/Runner.Listener --version
/opt/actions-runner/externals/node24/bin/node --version
for table in raw mangle nat filter; do sudo iptables -t $table -S >/dev/null; sudo iptables-legacy -t $table -S >/dev/null; done
sudo nft list ruleset >/dev/null; echo "iptables raw, mangle, nat, filter (nft and legacy) and nftables: ok"

step "network block"
for target in 192.168.0.1 192.168.1.1 10.0.0.1 10.200.0.1 100.100.100.100; do
  if ping -c 1 -W 1 $target >/dev/null 2>&1; then echo "REACHED $target"; exit 1; fi
done
curl -fsS -o /dev/null -w 'internet: HTTP %{http_code}\n' https://api.github.com/zen

step "docker build"
cat > Dockerfile <<'D'
FROM alpine:3.22
RUN apk add --no-cache curl && echo built > /built
CMD ["cat", "/built"]
D
docker build -q -t test-image . >/dev/null
[ "$(docker run --rm test-image)" = built ]; echo "image built and run"

step "init in a container"
# docker-init is Ubuntu's build of tini, not Docker's. Without it, the shell would be process 1.
[ "$(docker run --rm --init alpine:3.22 cat /proc/1/comm)" = docker-init ]; echo "docker run --init: ok"

step "compose"
mkdir -p site; echo "hello from compose" > site/index.html
cat > compose.yaml <<'C'
services:
  web:
    image: nginx:1.29-alpine
    ports: ["8080:80"]
    volumes: ["./site:/usr/share/nginx/html:ro"]
    healthcheck: { test: ["CMD", "wget", "-qO-", "http://127.0.0.1/"], interval: 1s }
  client:
    build: .
    command: ["curl", "-fsS", "http://web/"]
    depends_on: { web: { condition: service_healthy } }
C
docker compose --progress quiet up --build --detach --wait web
[ "$(docker compose --progress quiet run --rm client)" = "hello from compose" ]; echo "service name and bind mount: ok"
[ "$(curl -fsS http://localhost:8080/)" = "hello from compose" ]; echo "published port: ok"
docker compose --progress quiet down --volumes

step "service container"
# What the GitHub runner does for a job's "services:".
network=github_network_$$
docker network create $network >/dev/null
docker create --name redis --network $network --network-alias redis -p 6379 \
  --health-cmd "redis-cli ping" --health-interval 1s redis:8-alpine >/dev/null
docker start redis >/dev/null
for _ in $(seq 60); do [ -n "$(docker ps -q --filter name=redis --filter health=healthy)" ] && break; sleep 0.5; done
port=$(docker port redis 6379/tcp | head -n 1 | sed 's/.*://')
exec 3<>/dev/tcp/127.0.0.1/$port; printf 'PING\r\n' >&3; read -r reply <&3; echo "from the job: $reply"
[ "${reply%$'\r'}" = +PONG ]
docker run --rm --network $network redis:8-alpine redis-cli -h redis ping
docker rm -f redis >/dev/null; docker network rm $network >/dev/null

step "emulation"
case $(uname -m) in aarch64) other=linux/amd64 ;; *) other=linux/arm64 ;; esac
docker run --rm --platform $other alpine:3.22 uname -m
docker build -q --platform $other -t test-emulated . >/dev/null; echo "image built for $other"

step "leftovers"
# The next job must not find these.
docker run -d --name leftover --restart always -v leftover:/data alpine:3.22 sleep 1000 >/dev/null
docker network create leftover >/dev/null

step "done"
df -h /opt/actions-runner/_work / | cat
echo "ALL TESTS PASSED"
