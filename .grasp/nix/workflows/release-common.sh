# Sourced by the release commands; parameters come from the allocation.
release_identity() {
  commit=${NGIT_CI_COMMIT_SHA:?missing allocation commit}
  [[ $commit =~ ^[0-9a-f]{40}$ && $(git rev-parse HEAD) == "$commit" ]]
  [[ -z $(git status --porcelain --untracked-files=normal) ]]
  if [[ ${NGIT_CI_RELEASE_EVENT_ID:-} ]]; then
    tag=${NGIT_CI_RELEASE_VERSION:?missing release version}
    [[ ${NGIT_CI_RELEASE_CHANNEL:-} == stable ]]
  else
    [[ ${NGIT_CI_REF:-} == refs/tags/* ]]
    tag=${NGIT_CI_REF#refs/tags/}
  fi
  [[ $tag =~ ^v(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]?)\.(0|[1-9][0-9]?)$ ]]
}

bind_tag() {
  # Provider clones with --no-tags. Never overwrite an existing local ref.
  local ref="refs/tags/$tag"
  if ! git show-ref --verify --quiet "$ref"; then
    git update-ref "$ref" "$commit" ''
  fi
  [[ $(git rev-parse --verify "$ref^{commit}") == "$commit" ]]
}

build_release() {
  local output=$1 extra=${2:-} ref
  ref=$(python3 -B -c 'import json, pathlib, sys
print(json.dumps(pathlib.Path.cwd().as_uri().replace("file:", "git+file:", 1) + "?rev=" + sys.argv[1]))' "$commit")
  nix --extra-experimental-features 'nix-command flakes' build --no-link --print-out-paths \
    --option pure-eval true --expr "
      let source = builtins.getFlake $ref;
      in assert source.rev == \"$commit\";
      source.packages.${release_system}.${output}.override { releaseTag = \"$tag\"; $extra }
    "
}
