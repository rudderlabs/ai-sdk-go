# Releasing github.com/rudderlabs/ai-sdk-go

Releases are automated with [release-please](https://github.com/googleapis/release-please). A Go module is published by its git tag: there is no registry upload step.

## One-time setup (repository admins)

1. **GitHub App for release-please.** `release-please.yml` uses a GitHub App token, as in `ai-sdk-node`, so release PRs get CI checks. `vars.RELEASE_APP_CLIENT_ID` and `secrets.RELEASE_PRIVATE_KEY` are available to this repository as organization-level values; the app must also be **installed on this repository** (contents and pull-requests write).
2. **Branch protection** on `main`: require pull requests and the CI checks. Pull requests are squash-merged, so the PR title becomes the commit release-please reads.

## How release-please works here

- On every push to `main`, release-please opens or updates a `chore: release x.y.z` PR that bumps `Version` in `version.go` (`x-release-please-version` marker) and the manifest, and updates `CHANGELOG.md`. Before 1.0, `feat` and breaking changes bump the minor version and `fix` the patch version.
- Merging that PR tags `vX.Y.Z` (no component prefix, as Go modules require) and publishes a GitHub release.
- The tag is the release: `go get github.com/rudderlabs/ai-sdk-go@vX.Y.Z` resolves it. The Go module proxy (`proxy.golang.org`) and `pkg.go.dev` pick the tag up on first request.
- Never move or delete a published tag: the Go checksum database records each version's hash, and a changed tag breaks every consumer. Fix forward with a new version, or add a `retract` directive to `go.mod` for a bad one.

## Modules

The repository holds several Go modules (see `go.work`): the core `github.com/rudderlabs/ai-sdk-go` (tags `vX.Y.Z`; it includes `ruddermcpgo`), the integration modules `rudderopenai`, `rudderopenaiv4`, `rudderanthropic`, `rudderanthropicv2`, `ruddergenai`, `rudderbedrock` and `rudderotel`, and the `cmd/aicheck` command. Subdirectory modules use tags `<dir>/vX.Y.Z`, as Go requires. `cmd/aicheck`, `rudderopenaiv4`, and `rudderanthropicv2` start at 0.1.0 through `initial-version`. release-please versions each from the commits under its directory. `internal/conformance` and `examples` are never tagged.

`cmd/aicheck` depends on no core package (`go install` cannot follow a replace), so it releases on its own; its bundled schemas are copies of `spec/`, checked by its tests.

Each integration's `go.mod` requires a core release and replaces it with `../` for development; consumers ignore the replace. Each of those `require` lines carries an `x-release-please-version` marker, and the core package lists the integration `go.mod` files in `extra-files`. Every release PR that bumps the core therefore also raises each integration's core requirement to the new core version, so both tags point at a commit where the integrations require the core they were built against. The replace means the release PR builds before the core tag exists, and `go.sum` needs no change because a replaced module has no checksum entry. The untagged `examples` and `internal/conformance` modules carry the same marker, because `go mod tidy` raises their direct core requirement to match the integrations they use. Keep the marker on any new module's core `require` line and add its `go.mod` to the core's `extra-files`.

If release-please ever starts from the wrong commit, set `"bootstrap-sha"` in `release-please-config.json` to the commit of the last release and remove it after the next release PR.

## Test release tagging locally

From the repository root, use Node.js 24 and npm to install the release-please action's locked dependencies in a temporary directory. The test itself runs offline and does not create GitHub releases or tags.

```sh
(
  set -eu
  action_sha=$(sed -n 's/.*uses: googleapis\/release-please-action@\([0-9a-f]\{40\}\).*/\1/p' .github/workflows/release-please.yml)
  test -n "$action_sha"
  deps=$(mktemp -d)
  trap 'rm -rf "$deps"' EXIT
  for file in package.json package-lock.json; do
    curl -fsSL "https://raw.githubusercontent.com/googleapis/release-please-action/$action_sha/$file" -o "$deps/$file"
  done
  (cd "$deps" && npm ci --ignore-scripts --omit=dev --no-audit --no-fund --cache ./cache)
  NODE_PATH="$deps/node_modules" node --test .github/scripts/release-please_test.cjs
)
```
