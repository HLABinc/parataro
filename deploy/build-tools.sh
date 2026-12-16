#!/bin/sh
# 補助の道具(Go 製。launchd の lake-tunnel など)をホスト向けに out/bin へ組む。
#   deploy/build-tools.sh
# go は $GO、無ければ PATH の go。どちらも無ければ docker の golang イメージで組む。
set -eu
. "$(dirname "$0")/lib.sh"
ROOT=$(cd "$(dirname "$0")/.." && pwd)
OUT="$ROOT/out/bin"
GOOS=${GOOS:-$(uname -s | tr '[:upper:]' '[:lower:]')}
case $(uname -m) in
  x86_64 | amd64) HOST_ARCH=amd64 ;;
  arm64 | aarch64) HOST_ARCH=arm64 ;;
  *) HOST_ARCH=$(uname -m) ;;
esac
GOARCH=${GOARCH:-$HOST_ARCH}
# google-token と monitor はコンテナで動く。ホスト版は手元の確認用
TOOLS="parataroctl meet-patch lake-tunnel google-token monitor"

mkdir -p "$OUT"
if [ -n "${GO:-}" ]; then
  go=$GO
elif go=$(command -v go 2>/dev/null); then :; else
  go=
fi

if [ -n "$go" ]; then
  echo "go: $go ($GOOS/$GOARCH)"
  build() { (cd "$ROOT" && GOTOOLCHAIN=local GOFLAGS=-mod=mod CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" "$go" build -trimpath -o "out/bin/$1" "./cmd/$1"); }
else
  echo "go がないので golang:1.27.5-trixie で組みます" >&2
  if [ "$PLATFORM" = nas ]; then
    docker_check
  else
    command -v docker >/dev/null 2>&1 || { echo "go も docker もありません。go を入れるか GO=... を指定してください" >&2; exit 1; }
  fi
  build() {
    docker_cmd run --rm -v "$ROOT:/src" -w /src -u "$(id -u):$(id -g)" \
      -e HOME=/tmp -e CGO_ENABLED=0 -e GOOS="$GOOS" -e GOARCH="$GOARCH" \
      -e GOPATH=/tmp/gopath -e GOCACHE=/tmp/gocache -e GOFLAGS=-mod=mod \
      golang:1.27.5-trixie go build -trimpath -o "out/bin/$1" "./cmd/$1"
  }
fi

for t in $TOOLS; do
  if [ -d "$ROOT/cmd/$t" ]; then
    echo "build $t"
    build "$t"
  else
    echo "skip $t: cmd/$t がまだありません" >&2
  fi
done
ls -l "$OUT"
