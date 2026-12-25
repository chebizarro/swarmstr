#!/bin/sh
set -eu
dest="${DESTDIR:-}$2"
mkdir -p "$dest"
cp -R "$1/." "$dest/"
