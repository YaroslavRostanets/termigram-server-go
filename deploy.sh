#!/usr/bin/env bash
# Builds the working tree on this computer and runs it on the Pi's HA cluster in place of the NestJS
# workers, one by one. Docker is needed only on the Pi. On Windows run it from Git Bash.
#
#   ./deploy.sh
#   PI_HOST=pi@<address> ./deploy.sh    # from outside the LAN
#
# Back to NestJS: ../termigram-server/deploy-dev.sh
set -euo pipefail
cd "$(dirname "$0")"

lan=192.168.31.206
ssh=(ssh -o BatchMode=yes -o ConnectTimeout=10 -o "HostKeyAlias=$lan" -o StrictHostKeyChecking=yes "${PI_HOST:-pi@$lan}")

out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o "$out/" ./cmd/server ./cmd/benchdata
# The runtime stage of the Dockerfile, with the binaries built here
sed -e '1,/^RUN CGO_ENABLED/d' -e 's/^COPY --from=builder .*/COPY --chmod=755 server benchdata .\//' Dockerfile >"$out/Dockerfile"
cp docker-compose.ha.yml "$out/"
tar czf - -C "$out" . | "${ssh[@]}" 'mkdir -p ~/termigram-server-go && tar xzf - -C ~/termigram-server-go'

"${ssh[@]}" 'bash -s' <<'REMOTE'
set -euo pipefail
docker build -t termigram-server-go:latest ~/termigram-server-go </dev/null
cd ~/termigram-server
ha() { docker compose --env-file .env.ha -f docker-compose.ha.yml -f ../termigram-server-go/docker-compose.ha.yml "$@"; }
ha run --rm --no-deps migrate </dev/null
for n in 1 2; do
    ha up -d --no-deps --no-build --force-recreate "server-$n" </dev/null
    for _ in $(seq 60); do
        state=$(docker inspect -f '{{.State.Health.Status}}' "termigram-server-$n")
        [ "$state" = healthy ] && break
        sleep 2
    done
    if [ "$state" != healthy ]; then
        docker logs --tail 40 "termigram-server-$n"
        echo "server-$n is $state; stopping here" >&2
        exit 1
    fi
    echo "server-$n is healthy"
done
REMOTE
