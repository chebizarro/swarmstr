#!/usr/bin/env bash
# Fetch a public repository at an exact commit without forge credentials.
#
#   fetch-pinned.sh <https-url> <40-hex-sha> <dest> [--submodules]
#
# actions/checkout sends the running forge's token to the target host; on a
# Gitea/Forgejo runner that is the wrong credential for github.com and the
# fetch fails. Public dependencies are fetched anonymously and pinned by SHA.
set -euo pipefail
url=${1:?url} sha=${2:?sha} dest=${3:?dest} mode=${4:-}
[[ $sha =~ ^[0-9a-f]{40}$ ]] || { echo "fetch-pinned: commit must be a full 40-hex SHA: $sha" >&2; exit 2; }
export GIT_TERMINAL_PROMPT=0
git init -q "$dest"
git -C "$dest" -c credential.helper= fetch -q --depth=1 "$url" "$sha"
git -C "$dest" -c advice.detachedHead=false checkout -q FETCH_HEAD
[[ "$(git -C "$dest" rev-parse HEAD)" == "$sha" ]] || { echo "fetch-pinned: HEAD does not match $sha" >&2; exit 1; }
if [[ $mode == --submodules ]]; then
  git -C "$dest" -c credential.helper= submodule update -q --init --recursive
fi
