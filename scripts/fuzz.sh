#!/usr/bin/env bash
# fuzz.sh runs every Go fuzz test (func FuzzXxx(f *testing.F)) in every module
# of the repository, one target at a time, for a fixed time each.
#
#   scripts/fuzz.sh                  15s per target (pull requests)
#   FUZZTIME=5m scripts/fuzz.sh      longer (the nightly run)
#   FUZZ_SHARD=2/4 scripts/fuzz.sh   only the second quarter of the targets
#   scripts/fuzz.sh -list            print the targets without running them
#
# Targets are numbered in a fixed order and FUZZ_SHARD=i/n runs those whose
# number is i modulo n, so n jobs together run every target once. CI runs the
# nightly in shards because the targets at 5 minutes each don't fit in one
# job's time limit, and a job that runs out of time never reaches the later
# targets at all.
#
# The golden apps' sign-in modules (examples/*/internal/modules/auth) are
# skipped: orb new copies them from gorbital/authhttp, CI fails when a copy
# differs, and their fuzz tests are the library's, so fuzzing them again
# tests the same code. FUZZ_COPIES=1 includes them.
#
# A failing target doesn't stop the others. Go saves each input that failed
# under the package's testdata/fuzz/<FuzzXxx>/; the script copies the new ones
# to $FUZZ_FAILURES (default fuzz-failures/) with their paths, for CI to
# upload, and exits 1. To reproduce, copy an input back and run
# go test -run '^FuzzXxx$' in the package; commit it as a regression seed with
# the fix.
set -euo pipefail

fuzztime=${FUZZTIME:-15s}
failures=${FUZZ_FAILURES:-fuzz-failures}
shard=${FUZZ_SHARD:-1/1}
copies=${FUZZ_COPIES:-}
list_only=""
case "${1:-}" in
  "") ;;
  -list) list_only=1 ;;
  *) echo "usage: [FUZZTIME=15s] scripts/fuzz.sh [-list]" >&2; exit 2 ;;
esac

if [[ ! $shard =~ ^([0-9]+)/([0-9]+)$ ]] || (( 10#${BASH_REMATCH[1]} < 1 || 10#${BASH_REMATCH[1]} > 10#${BASH_REMATCH[2]} )); then
  echo "FUZZ_SHARD must be i/n with 1 <= i <= n, such as 2/4; got $shard" >&2
  exit 2
fi
# Base 10, so a leading zero (08/09) isn't read as octal.
shard_index=$((10#${BASH_REMATCH[1]}))
shard_count=$((10#${BASH_REMATCH[2]}))

root=$(git rev-parse --show-toplevel)
cd "$root"

# Modules: every go.mod except the throwaway spikes, test data and the
# examples repository scripts/examples.sh checks out under .examples.
modules=$(find . -name go.mod -not -path './spikes/*' -not -path './.examples/*' -not -path '*/testdata/*' -not -path '*/node_modules/*' -exec dirname {} \; | sort)

targets=0
ran=0
status=0
for module in $modules; do
  # Each package of the module (nested modules excluded by go list) with its
  # test files.
  packages=$(cd "$module" && go list -f '{{.Dir}}{{range .TestGoFiles}} {{.}}{{end}}{{range .XTestGoFiles}} {{.}}{{end}}' ./...)
  while read -r dir files; do
    [[ -n $files ]] || continue
    if [[ -z $copies && $dir == "$root"/examples/*/internal/modules/auth* ]]; then
      continue
    fi
    names=$(cd "$dir" && sed -nE 's/^func (Fuzz[A-Za-z0-9_]*)\(.*\*testing\.F\).*/\1/p' $files | sort -u)
    for name in $names; do
      targets=$((targets + 1))
      (( (targets - 1) % shard_count == shard_index - 1 )) || continue
      ran=$((ran + 1))
      rel=.
      [[ $dir != "$root" ]] && rel=${dir#"$root"/}
      if [[ -n $list_only ]]; then
        echo "$rel $name"
        continue
      fi
      echo "== $rel $name ($fuzztime)"
      if out=$(cd "$dir" && go test -run '^$' -fuzz "^${name}\$" -fuzztime "$fuzztime" . 2>&1); then
        printf '%s\n' "$out"
      else
        printf '%s\n' "$out"
        inputs=$(git ls-files --others --exclude-standard -- "$rel/testdata/fuzz/$name")
        # A target that fails writes the input it failed on under testdata/fuzz.
        # The engine can also stop with "context deadline exceeded" when
        # $fuzztime runs out while it is still minimising a newly interesting
        # input: that leaves no input behind and says nothing about the code,
        # so it is a warning, not a failure.
        if [[ -z $inputs && $out == *"context deadline exceeded"* ]]; then
          echo "warning: $rel $name ran out of time before it finished; no failing input" >&2
        else
          echo "FAIL: $rel $name" >&2
          status=1
          while IFS= read -r input; do
            [[ -n $input ]] || continue
            mkdir -p "$failures/$(dirname "$input")"
            cp "$input" "$failures/$input"
            echo "failing input saved: $input" >&2
          done <<< "$inputs"
        fi
      fi
    done
  done <<< "$packages"
done

echo "$ran of $targets fuzz targets (shard $shard)"
exit $status
