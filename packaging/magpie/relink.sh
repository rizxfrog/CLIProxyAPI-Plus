#!/usr/bin/env bash
# Run from a fresh directory containing the verified Bun materials release.
set -euo pipefail
cd "$(dirname "$0")"
case "${1:-}" in
  prepare)
    sha256sum -c SHA256SUMS
    for project in bun WebKit tinycc; do
      if [[ -e "$project" || -L "$project" ]]; then
        echo "Refusing to replace $project; use a fresh directory" >&2
        exit 1
      fi
    done
    for project in bun WebKit tinycc; do
      # Only concatenate the parts listed in the verified manifest, in order.
      while read -r _ file; do
        if [[ $file == "$project-"*.tar.gz.[0-9][0-9][0-9] ]]; then
          cat -- "$file"
        fi
      done < SHA256SUMS | tar -xzf -
    done
    # --local-deps bypasses Bun's automatic patch step.
    while read -r strip path; do
      patch -d tinycc -p"$strip" -f < "bun/$path"
    done < TinyCC-patches.txt
    echo 'Edit WebKit or tinycc as desired, then run: bash relink.sh build'
    ;;
  build)
    case "$(uname -sm)" in
      'Linux x86_64') baseline=on ;;
      'Linux aarch64') baseline=off ;;
      *) echo 'Build natively on glibc Linux amd64 or arm64' >&2; exit 1 ;;
    esac
    unset BUILDKITE_COMMIT GITHUB_SHA
    GIT_SHA=$(awk -F/ '/^bun https:/ { print $NF }' REDISTRIBUTION.txt)
    [[ $GIT_SHA =~ ^[0-9a-f]{40}$ ]]
    export GIT_SHA
    export BUN_WEBKIT_PATH="$PWD/WebKit"
    cd bun
    bun install --frozen-lockfile
    bun run build:release:local --webkit=local --baseline="$baseline" --local-deps=tinycc=../tinycc
    ./build/release-local/bun --version
    ;;
  *) echo 'Usage: bash relink.sh prepare|build' >&2; exit 1 ;;
esac
