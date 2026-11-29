#!/usr/bin/env bash
# gorelease.sh runs gorelease for the modules a release tags, BEFORE the
# tags exist, against each module's previous release tag:
#
#   scripts/gorelease.sh v0.3.7                  # every released module
#   scripts/gorelease.sh v0.3.7 . modules/auth   # these module directories
#
# A module that requires gorbital.dev or a sibling at the new version can't
# load that version from the module proxy until it is tagged, so
# internal/tools/localproxy serves every module of the commit at the new
# version from a directory, and GOPROXY falls back to proxy.golang.org for
# everything else. It runs in a temporary worktree of HEAD with its own
# module cache, so the unreleased versions never reach your module cache,
# and changes nothing in your checkout. Commit first: uncommitted changes
# are not checked.
#
# gorelease judges compatibility by the Go rules, under which a v0 module
# may change its API in any release. The project's rule is stricter: a
# patch release changes no exported API (ADR-0015, ADR-0054). So for a
# patch, any change gorelease lists, compatible or not, fails the module.
set -euo pipefail

version=${1:?usage: gorelease.sh <version> [module directory ...]}
shift
if [[ ! $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "gorelease.sh: $version is not a version such as v1.2.3" >&2
  exit 2
fi

cd "$(git rev-parse --show-toplevel)"
repo=$PWD
gorelease=$(command -v gorelease || true)
if [[ -z $gorelease ]]; then
  echo "gorelease.sh: gorelease isn't on PATH: go install golang.org/x/exp/cmd/gorelease@<the version release-library.yml pins>" >&2
  exit 2
fi

dirs=("$@")
if [[ ${#dirs[@]} -eq 0 ]]; then
  # The modules a release tags (ADR-0081), as set-requirements.sh lists them.
  dirs=(.)
  while IFS= read -r mod; do
    dirs+=("$(dirname "$mod")")
  done < <(find modules -name go.mod -not -path '*/testdata/*' | sort)
  [[ -f gorbital/go.mod ]] && dirs+=(gorbital)
  [[ -f cli/go.mod ]] && dirs+=(cli)
fi

tmp=$(mktemp -d)
cleanup() {
  git -C "$repo" worktree remove --force "$tmp/tree" >/dev/null 2>&1 || true
  chmod -R u+w "$tmp" 2>/dev/null || true
  rm -rf "$tmp"
}
trap cleanup EXIT
git worktree add --quiet --detach "$tmp/tree" HEAD
start=$(git -C "$tmp/tree" rev-parse HEAD)

go run -C "$tmp/tree/internal/tools/localproxy" . -root "$tmp/tree" -version "$version" -out "$tmp/proxy"

export GOMODCACHE="$tmp/modcache" GOFLAGS=-modcacherw GOWORK=off
export GOPROXY="file://$tmp/proxy,https://proxy.golang.org" GONOSUMDB=gorbital.dev
unset GOPRIVATE GONOPROXY

# minor prints a version's major and minor, such as v0.3 for v0.3.7.
minor() { [[ $1 =~ ^(v[0-9]+\.[0-9]+)\. ]] && echo "${BASH_REMATCH[1]}"; }

failed=()
for dir in "${dirs[@]}"; do
  dir=${dir%/}
  [[ -f "$tmp/tree/$dir/go.mod" ]] || { echo "gorelease.sh: no module in $dir" >&2; failed+=("$dir"); continue; }
  prefix=""
  [[ $dir != . ]] && prefix="$dir/"
  module=$(sed -n 's/^module //p' "$tmp/tree/$dir/go.mod")

  # The newest earlier release tag of the module, ignoring pre-releases;
  # releases before the rename to gorbital.dev had another module path.
  base=$(git tag --list "${prefix}v*" --sort=-v:refname |
    grep -E "^${prefix}v[0-9]+\.[0-9]+\.[0-9]+$" |
    grep -v -x "${prefix}${version}" | head -n 1 || true)
  if [[ -n $base && "$(git show "$base:${prefix}go.mod" 2>/dev/null | sed -n 's/^module //p')" != "$module" ]]; then
    base=""
  fi
  base=${base##*/}

  # The replace directives that make this repository work leave the
  # siblings' sums out of go.sum, which gorelease reports as missing. Add
  # them, as a consumer's go mod tidy would, in a commit of the temporary
  # worktree only: gorelease refuses uncommitted changes.
  git -C "$tmp/tree" reset --quiet --hard "$start"
  git -C "$tmp/tree" clean --quiet -d --force
  (
    cd "$tmp/tree/$dir"
    cp go.mod "$tmp/go.mod.keep"
    # Only replace lines name a module with =>; drop the gorbital.dev ones.
    for old in $(grep -v '^[[:space:]]*//' go.mod | sed -nE 's/^[[:space:]]*(replace[[:space:]]+)?(gorbital\.dev[^[:space:]]*)([[:space:]]+v[^[:space:]]+)?[[:space:]]+=>.*/\2/p' | sort -u); do
      go mod edit -dropreplace="$old"
    done
    go mod tidy >/dev/null
    cp "$tmp/go.mod.keep" go.mod
  )
  # go mod tidy writes a go.sum where there was none.
  if [[ -n "$(git -C "$tmp/tree" status --porcelain)" ]]; then
    git -C "$tmp/tree" add --all
    git -C "$tmp/tree" -c user.name=gorelease.sh -c user.email=gorelease.sh@localhost \
      commit --quiet --message "go.sum for gorelease"
  fi

  echo "== $module $version (base ${base:-none})"
  set +e
  if [[ -z $base ]]; then
    out=$(cd "$tmp/tree/$dir" && "$gorelease" -base=none -version="$version" 2>&1)
  else
    out=$(cd "$tmp/tree/$dir" && "$gorelease" -base="$base" -version="$version" 2>&1)
  fi
  status=$?
  set -e
  echo "$out"
  if [[ $status -ne 0 ]]; then
    failed+=("$dir")
    continue
  fi
  if [[ -n $base && "$(minor "$base")" == "$(minor "$version")" ]] && grep -qE '^## (incompatible|compatible) changes' <<<"$out"; then
    echo "gorelease.sh: $base to $version is a patch release, and a patch changes no exported API (ADR-0015)" >&2
    failed+=("$dir")
  fi
done

if [[ ${#failed[@]} -gt 0 ]]; then
  echo "gorelease.sh: ${#failed[@]} of ${#dirs[@]} modules failed: ${failed[*]}" >&2
  exit 1
fi
echo "gorelease.sh: ${#dirs[@]} modules pass for $version"
