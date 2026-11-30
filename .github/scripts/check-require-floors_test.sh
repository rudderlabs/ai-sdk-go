#!/usr/bin/env bash
# Runs check-require-floors.sh on base and head versions of a root go.mod committed to a scratch
# repo, and compares its output with the expected lines.
# Usage: .github/scripts/check-require-floors_test.sh
set -euo pipefail

check="$(cd "$(dirname "$0")" && pwd)/check-require-floors.sh"
repo=$(mktemp -d)
trap 'rm -rf "$repo"' EXIT
git -C "$repo" init -q
failed=0

commit() {
  printf 'module github.com/rudderlabs/ai-sdk-go\n\ngo 1.26.11\n\n%s\n' "$1" > "$repo/go.mod"
  git -C "$repo" add go.mod
  git -C "$repo" -c user.name=test -c user.email=test@example.com commit -q --allow-empty -m test
}

# expect <name> <base requires> <head requires> <expected output>
expect() {
  commit "$2"
  commit "$3"
  got=$(cd "$repo" && "$check" HEAD^1 HEAD)
  if [ "$got" = "$4" ]; then
    echo "ok   $1"
  else
    printf 'FAIL %s\n  want: %s\n  got:  %s\n' "$1" "$4" "$got"
    failed=1
  fi
}

raised='.: golang.org/x/text v0.42.0 -> v0.44.0'
expect 'direct raise' 'require golang.org/x/text v0.42.0' 'require golang.org/x/text v0.44.0' "$raised"
expect 'quoted path' 'require golang.org/x/text v0.42.0' 'require "golang.org/x/text" v0.44.0' "$raised"
expect 'quoted version' 'require golang.org/x/text v0.42.0' 'require golang.org/x/text "v0.44.0"' "$raised"
expect 'indented block' 'require golang.org/x/text v0.42.0' $'  require (\n\t\tgolang.org/x/text v0.44.0\n  )' "$raised"
expect 'indirect to direct' 'require golang.org/x/text v0.42.0 // indirect' 'require golang.org/x/text v0.44.0' "$raised"
expect 'highest of duplicate base lines' $'require (\n\tgolang.org/x/text v0.44.0\n\tgolang.org/x/text v0.42.0\n)' 'require golang.org/x/text v0.43.0' ''
expect 'indirect raise' 'require golang.org/x/text v0.42.0 // indirect' 'require golang.org/x/text v0.44.0 // indirect' ''
expect 'lowered' 'require golang.org/x/text v0.44.0' 'require golang.org/x/text v0.42.0' ''
expect 'new require' '' 'require golang.org/x/text v0.44.0' ''
expect 'own module' 'require github.com/rudderlabs/ai-sdk-go/rudderopenai v0.1.0' 'require github.com/rudderlabs/ai-sdk-go/rudderopenai v0.2.0' ''
expect 'numeric minor' 'require example.com/m v1.9.0' 'require example.com/m v1.10.0' '.: example.com/m v1.9.0 -> v1.10.0'
expect 'pre-release to release' 'require example.com/m v1.0.0-rc.1' 'require example.com/m v1.0.0' '.: example.com/m v1.0.0-rc.1 -> v1.0.0'
expect 'pre-release identifiers' 'require example.com/m v1.0.0-alpha.1' 'require example.com/m v1.0.0-alpha.beta' '.: example.com/m v1.0.0-alpha.1 -> v1.0.0-alpha.beta'
expect 'pseudo-version' 'require example.com/m v0.0.0-20260101000000-aaaaaaaaaaaa' 'require example.com/m v0.0.0-20260201000000-bbbbbbbbbbbb' '.: example.com/m v0.0.0-20260101000000-aaaaaaaaaaaa -> v0.0.0-20260201000000-bbbbbbbbbbbb'
expect 'incompatible unchanged' 'require example.com/m v2.0.0+incompatible' 'require example.com/m v2.0.0+incompatible' ''

exit "$failed"
