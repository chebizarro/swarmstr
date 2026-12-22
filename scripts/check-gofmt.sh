#!/bin/bash
set -eo pipefail

gofmt="$(go env GOROOT)/bin/gofmt"

# The emoji table is generated but does not have a standard Go header.
unformatted=$(
    git ls-files --deduplicate -z -- '*.go' ':(exclude,glob)**/vendor/**' \
        ':(exclude,literal)internal/gateway/methods/reaction_emoji_table.go' |
        (
            files=()
            while IFS= read -r -d '' file; do
                dir=$file
                while [[ $dir == */* ]]; do
                    dir=${dir%/*}
                    if [[ -f "$dir/go.mod" ]]; then
                        continue 2
                    fi
                done
                if grep -aqE '^// Code generated .* DO NOT EDIT\.$' "$file"; then
                    continue
                fi
                files+=("./$file")
            done
            if ((${#files[@]})); then
                "$gofmt" -l "${files[@]}"
            fi
        )
)

if [[ -n $unformatted ]]; then
    printf 'Run gofmt on these files:\n%s\n' "$unformatted" >&2
    exit 1
fi
