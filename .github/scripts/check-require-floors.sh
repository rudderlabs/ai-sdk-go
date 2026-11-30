#!/usr/bin/env bash
# Prints each direct require that a published module's go.mod raises between two git refs, as
# "<module>: <path> <old> -> <new>". Users inherit these versions as minimums, so CI fails on any
# output unless the PR has the floor-bump label. Indirect requires and go.sum are not checked.
# Usage: .github/scripts/check-require-floors.sh <base-ref> <head-ref>
set -euo pipefail

base=$1
head=$2

# The published modules; internal/conformance and examples are not published.
modules=(. rudderopenai rudderanthropic ruddergenai rudderbedrock rudderotel cmd/aicheck)

# Prints "<path> <version> <direct|indirect>" for each require of the go.mod on stdin.
requires() {
  awk '
    /^require[ \t]*\(/ { block = 1; next }
    block && /^\)/ { block = 0; next }
    block || /^require[ \t]/ {
      line = $0
      sub(/^require[ \t]+/, "", line)
      kind = line ~ /\/\/[ \t]*indirect[ \t]*(;|$)/ ? "indirect" : "direct"
      sub(/[ \t]*\/\/.*/, "", line)
      $0 = line
      if (NF == 2) print $1, $2, kind
    }
  '
}

for module in "${modules[@]}"; do
  file="${module#.}/go.mod"
  file="${file#/}"
  # A module new in head has no floors to raise.
  git cat-file -e "$base:$file" 2>/dev/null || continue
  awk -v module="$module" '
    # Semantic version precedence (semver.org, item 11); build metadata such as +incompatible is ignored.
    function semcmp(a, b,    i, ra, rb, pa, pb, na, nb, da, db) {
      sub(/^v/, "", a); sub(/^v/, "", b)
      sub(/\+.*/, "", a); sub(/\+.*/, "", b)
      ra = ""; rb = ""
      if ((i = index(a, "-")) > 0) { ra = substr(a, i + 1); a = substr(a, 1, i - 1) }
      if ((i = index(b, "-")) > 0) { rb = substr(b, i + 1); b = substr(b, 1, i - 1) }
      split(a, pa, "."); split(b, pb, ".")
      for (i = 1; i <= 3; i++) if (pa[i] + 0 != pb[i] + 0) return pa[i] + 0 < pb[i] + 0 ? -1 : 1
      if (ra == rb) return 0
      if (ra == "") return 1
      if (rb == "") return -1
      na = split(ra, pa, "."); nb = split(rb, pb, ".")
      for (i = 1; i <= na && i <= nb; i++) {
        if (pa[i] "" == pb[i] "") continue
        da = pa[i] ~ /^[0-9]+$/; db = pb[i] ~ /^[0-9]+$/
        if (da && db) return pa[i] + 0 < pb[i] + 0 ? -1 : 1
        if (da != db) return da ? -1 : 1
        return pa[i] "" < pb[i] "" ? -1 : 1
      }
      return na < nb ? -1 : na > nb
    }
    # Base versions count whether direct or indirect: making a dependency direct at a higher version raises its floor.
    NR == FNR { old[$1] = $2; next }
    # Modules of this repo move with each release (release-please), not as third-party floors.
    $1 == "github.com/rudderlabs/ai-sdk-go" || index($1, "github.com/rudderlabs/ai-sdk-go/") == 1 { next }
    $3 == "direct" && ($1 in old) && semcmp($2, old[$1]) > 0 { print module ": " $1 " " old[$1] " -> " $2 }
  ' <(git show "$base:$file" | requires) <(git show "$head:$file" | requires)
done
