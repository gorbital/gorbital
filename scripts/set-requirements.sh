#!/usr/bin/env bash
# set-requirements.sh points the gorbital.dev requirements of this
# repository's modules, golden apps and tools at one version, and checks
# that they all already do. A tool's direct requirements are its own (below).
#
#   scripts/set-requirements.sh v0.3.2           rewrite them
#   scripts/set-requirements.sh v0.3.2 --check   check only; write nothing
#
# A release tags the root module, every module under modules/, gorbital/ and
# the CLI at one version, so a module that requires a sibling at any other
# version ships a combination the repository never built: here the replace
# directives hide it, and a consumer, who has no replace directives, gets
# whatever the requirement names. v0.3.0 shipped that way and did not build
# for anyone who downloaded it.
#
# The go.mod files that follow the library are kept in step too, so the
# release commit's go.mod changes are the script's output and no requirement
# is edited by hand:
#
#   examples/*/go.mod, examples/v0.1/*/go.mod  the golden apps. orb new
#       writes the requirements they name into every app it generates, and
#       TestGoModMatchesGolden fails when the two differ. v0.3.6's first
#       release commit missed them.
#   internal/tools/*/go.mod  the repository's own tools. Only their
#       "// indirect" gorbital.dev requirements, which go mod tidy derives
#       from the library; a direct requirement there is the tool's own
#       choice (contracts pins openapi v0.1.0) and its replace directive
#       decides what builds.
#
# scripts/release.sh calls --check before it creates any tag. Run the rewrite
# yourself when preparing a release, and commit the result: a tag cannot be
# moved or deleted once it reaches the module proxy.
set -euo pipefail

version=${1:-}
mode=${2:-}
if [[ ! $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]]; then
  echo "usage: scripts/set-requirements.sh vX.Y.Z [--check]" >&2
  exit 2
fi
if [[ -n $mode && $mode != --check ]]; then
  echo "unknown option $mode" >&2
  exit 2
fi

cd "$(git rev-parse --show-toplevel)"

# The modules a release tags (ADR-0081): the root, every module under
# modules/, the composition module and the CLI.
dirs=(.)
while IFS= read -r mod; do
  dirs+=("$(dirname "$mod")")
done < <(find modules -name go.mod -not -path '*/testdata/*' | sort)
[[ -f gorbital/go.mod ]] && dirs+=(gorbital)
[[ -f cli/go.mod ]] && dirs+=(cli)

# The go.mod files that follow the library: the golden apps, then the tools.
apps=()
while IFS= read -r mod; do
  apps+=("$(dirname "$mod")")
done < <(find examples -name go.mod -not -path '*/testdata/*' 2>/dev/null | sort)
tools=()
while IFS= read -r mod; do
  tools+=("$(dirname "$mod")")
done < <(find internal/tools -mindepth 2 -maxdepth 2 -name go.mod 2>/dev/null | sort)

# requirements prints "<module path> <version>" for each gorbital.dev module
# the go.mod in $1 requires; with $2 set to indirect, only the requirements
# marked "// indirect". A replace directive names no version, so it does not
# match. This is the reader scripts/release.sh has always used.
requirements() {
  local only=${2:-}
  grep -v '=>' "$1/go.mod" |
    { if [[ $only == indirect ]]; then grep -E '//[[:space:]]*indirect' || true; else cat; fi; } |
    sed -nE 's/^[[:space:]]*(require[[:space:]]+)?(gorbital\.dev(\/[^[:space:]]*)?)[[:space:]]+(v[^[:space:]]+).*/\2 \4/p'
}

status=0
changed=0
# follow checks, or rewrites, the requirements of the go.mod in $1 that
# requirements "$1" "$2" lists.
follow() {
  local dir=$1 only=${2:-}
  while read -r path req; do
    [[ -z $path ]] && continue
    if [[ $req == "$version" ]]; then
      continue
    fi
    if [[ $mode == --check ]]; then
      echo "$dir/go.mod requires $path $req, want $version" >&2
      status=1
      continue
    fi
    go mod edit -require="$path@$version" "$dir/go.mod"
    echo "$dir/go.mod: $path $req -> $version"
    changed=$((changed + 1))
  done < <(requirements "$dir" "$only")
}

for dir in "${dirs[@]}"; do
  follow "$dir"
done
for dir in ${apps[@]+"${apps[@]}"}; do
  follow "$dir"
done
for dir in ${tools[@]+"${tools[@]}"}; do
  follow "$dir" indirect
done

# recipes.LibraryVersion is the version orb new writes into an app it
# generates. An app created outside this repository has no replace
# directives, so this must name a version the module proxy already has:
# on main it is the last published release, and only the release commit
# moves it, immediately before the tag is pushed.
recipes=cli/internal/recipes/recipes.go
library=$(sed -nE 's/^[[:space:]]*LibraryVersion = "(v[^"]+)".*/\1/p' "$recipes")
if [[ -z $library ]]; then
  echo "$recipes: no LibraryVersion constant" >&2
  exit 1
fi
if [[ $library != "$version" ]]; then
  if [[ $mode == --check ]]; then
    echo "$recipes has LibraryVersion $library, want $version" >&2
    status=1
  else
    sed -i.bak -E "s/^([[:space:]]*LibraryVersion = )\"v[^\"]+\"/\1\"$version\"/" "$recipes"
    rm -f "$recipes.bak"
    echo "$recipes: LibraryVersion $library -> $version"
    changed=$((changed + 1))
  fi
fi

if [[ $mode == --check ]]; then
  [[ $status -eq 0 ]] || exit 1
  echo "Every gorbital.dev requirement in ${#dirs[@]} modules and ${#apps[@]} golden apps, the indirect ones in ${#tools[@]} tools, and recipes.LibraryVersion, name $version."
  exit 0
fi

if [[ $changed -eq 0 ]]; then
  echo "Nothing to change: ${#dirs[@]} modules, ${#apps[@]} golden apps, ${#tools[@]} tools and recipes.LibraryVersion already name $version."
else
  echo "Rewrote $changed requirement(s) across ${#dirs[@]} modules, ${#apps[@]} golden apps and ${#tools[@]} tools."
  echo "Review the diff, then run: scripts/set-requirements.sh $version --check"
fi
