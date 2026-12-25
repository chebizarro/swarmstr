#!/bin/sh
set -eu
configure="$(cd "$(dirname "$1")" && pwd)/configure"
output="$(cd "$2" && pwd)"
mkdir -p "$output/upstream-build"
cd "$output/upstream-build"
"$configure" --disable-tcl --disable-load-extension
make sqlite3.c sqlite3.h
cp sqlite3.c sqlite3.h "$output/"
