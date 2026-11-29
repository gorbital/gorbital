#!/usr/bin/env bash
# wait-for-release.sh waits until a tagged module, and every gorbital.dev
# module it requires, downloads from proxy.golang.org and verifies against
# sum.golang.org at the version, as a consumer's go get would:
#
#   scripts/wait-for-release.sh modules/auth v0.3.7
#   scripts/wait-for-release.sh all v0.3.7             # every released module
#   WAIT_MINUTES=1 scripts/wait-for-release.sh . v0.3.99   # gives up after a minute
#
# A tag push doesn't make a version downloadable at once. The proxy fetches
# it from GitHub on first request, sum.golang.org answers "unknown
# revision" until it has, and a module asked for too early can be refused
# from the proxy's cache for half an hour. A release tags 22 modules three
# at a time, so a module's siblings may not be pushed yet when its own tag
# triggers the consumer check. It polls once a minute for WAIT_MINUTES
# (default 45) and exits 1 naming what still doesn't resolve.
set -euo pipefail

dir=${1:?usage: wait-for-release.sh <module directory> <version>}
version=${2:?usage: wait-for-release.sh <module directory> <version>}
minutes=${WAIT_MINUTES:-45}

cd "$(git rev-parse --show-toplevel)"
if [[ $dir == all ]]; then
  # The modules a release tags (ADR-0081), as set-requirements.sh lists them.
  mods=()
  while IFS= read -r mod; do
    mods+=("$(sed -n 's/^module //p' "$mod")")
  done < <(echo go.mod; find modules -name go.mod -not -path '*/testdata/*' | sort; ls gorbital/go.mod cli/go.mod 2>/dev/null)
else
  [[ -f "$dir/go.mod" ]] || { echo "wait-for-release.sh: no module in $dir" >&2; exit 2; }
  # The module, then its gorbital.dev requirements that name this version;
  # others were released earlier and resolve already.
  mods=("$(sed -n 's/^module //p' "$dir/go.mod")")
  while read -r path req; do
    [[ $req == "$version" ]] && mods+=("$path")
  done < <(grep -v '=>' "$dir/go.mod" |
    sed -nE 's/^[[:space:]]*(require[[:space:]]+)?(gorbital\.dev(\/[^[:space:]]*)?)[[:space:]]+(v[^[:space:]]+).*/\2 \4/p')
fi

tmp=$(mktemp -d)
cleanup() { chmod -R u+w "$tmp" 2>/dev/null || true; rm -rf "$tmp"; }
trap cleanup EXIT
# Its own module cache, so a version already downloaded here doesn't hide
# one the proxy can't serve.
export GOMODCACHE="$tmp/modcache" GOFLAGS=-modcacherw GOWORK=off
export GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org
# Settings from go env -w would outlive the unsets.
export GOENV=off
unset GOPRIVATE GONOPROXY GONOSUMDB GONOSUMCHECK GOINSECURE

deadline=$((SECONDS + minutes * 60))
waiting=("${mods[@]}")
while :; do
  left=()
  errors=""
  for m in "${waiting[@]}"; do
    if ! (cd "$tmp" && go mod download "$m@$version") >/dev/null 2>"$tmp/err"; then
      left+=("$m")
      errors+="  $m: $(tail -n 1 "$tmp/err")"$'\n'
    fi
  done
  if [[ ${#left[@]} -eq 0 ]]; then
    echo "wait-for-release.sh: ${#mods[@]} modules resolve at $version"
    exit 0
  fi
  if ((SECONDS >= deadline)); then
    echo "wait-for-release.sh: after $minutes minutes, ${#left[@]} of ${#mods[@]} modules still don't resolve at $version: ${left[*]}" >&2
    printf 'wait-for-release.sh: the errors:\n%s' "$errors" >&2
    exit 1
  fi
  echo "not yet at $version: ${left[*]}"
  waiting=("${left[@]}")
  sleep 60
done
