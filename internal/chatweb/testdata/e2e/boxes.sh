#!/bin/sh
# TestE2E with its browsers in containers, as on a Mac: the test itself runs in a container in the
# helper's place. Needs Docker and the chats' base image (node); run from the repository's root.
set -e
base=${1:?usage: boxes.sh <a switchboard/base image> [docker run options, e.g. -e SB_BROWSER_E2E_SOAK=20]}
shift
name=sb-browser-e2e
dir=$(mktemp -d)
trap 'docker ps -aq --filter label=$name | xargs -r docker rm -f >/dev/null; docker volume rm -f $name >/dev/null; docker rmi -f $name >/dev/null; rm -rf "$dir"' EXIT
cp -r images/vm/. "$dir"
export CGO_ENABLED=0
go build -o "$dir/swbctl" ./cmd/swbctl
docker build -q --target sbvm-helper -t $name "$dir"
go test -c -o "$dir/web.test" ./internal/chatweb
docker create --name $name-cli $name >/dev/null
docker cp -q $name-cli:/usr/local/bin/docker "$dir/docker"
docker cp -q $name-cli:/usr/local/libexec/docker "$dir/libexec"
docker rm $name-cli >/dev/null
docker volume create $name >/dev/null
at=$(docker volume inspect -f '{{.Mountpoint}}' $name)
docker create --name $name --label $name --init --privileged --pid host --cgroupns host --user 0 \
  -v /var/run/docker.sock:/var/run/docker.sock -v $name:"$at" \
  -e SB_BROWSER_E2E_DIR="$at" -e SB_BROWSER_E2E_SRC=/src -e SB_BROWSER_E2E_BOXES=$name -e SB_BROWSER_E2E_USER=sb-chat "$@" \
  --entrypoint sh "$base" -c 'useradd -r -u 900 -U sb-chat && exec /web.test -test.run "^TestE2E$" -test.v' >/dev/null
docker cp -q "$dir/docker" $name:/usr/local/bin/docker
docker cp -q "$dir/libexec" $name:/usr/local/libexec/docker
docker cp -q "$dir/web.test" $name:/web.test
git archive --prefix=src/ HEAD runner images/browser internal/chatweb/testdata | docker cp -q - $name:/
docker start -a $name
