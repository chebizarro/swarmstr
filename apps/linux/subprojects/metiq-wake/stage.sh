#!/bin/sh
set -eu
"$1" -S "$2" -B "$3" -G Ninja -DCMAKE_BUILD_TYPE=Release
"$1" --build "$3" --target wake-spotter-smoke --parallel 4
ctest --test-dir "$3" --output-on-failure

"$1" --install "$3" --prefix "$4"
touch "$5"
