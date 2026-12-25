#!/usr/bin/env bash
# Ubuntu 24.04 ships GStreamer 1.24 but disables webrtcdsp and only
# packages webrtc-audio-processing 0.3 (the plugin needs the 1.x API).
# Build the missing plugin in a private CI directory, not into system paths.
set -euo pipefail
work=${1:?absolute build directory required}
mkdir -p "$work"
cd "$work"

apm='webrtc-audio-processing-1.3'
gst='gst-plugins-bad-1.24.2'
curl -fsSL -o "$apm.tar.gz" "https://www.freedesktop.org/software/pulseaudio/webrtc-audio-processing/$apm.tar.gz"
curl -fsSL -o "$gst.tar.xz" "https://gstreamer.freedesktop.org/src/gst-plugins-bad/$gst.tar.xz"
sha256sum -c <<EOF
95552fc17faa0202133707bbb3727e8c2cf64d4266fe31bfdb2298d769c1db75  $apm.tar.gz
448e32787bc82b586c6cb2f81c9a8ef404fea4f77f25566fe06e597a3f59136b  $gst.tar.xz
EOF
tar -xf "$apm.tar.gz"
tar -xf "$gst.tar.xz"

meson setup apm-build "$apm" --buildtype=release --wrap-mode=nofallback \
  --prefix="$PWD/apm" --libdir=lib
meson compile -C apm-build --jobs 4
meson install -C apm-build

export PKG_CONFIG_PATH="$PWD/apm/lib/pkgconfig${PKG_CONFIG_PATH:+:$PKG_CONFIG_PATH}"
meson setup gst-build "$gst" --buildtype=release --wrap-mode=nofallback \
  -Dauto_features=disabled -Dwebrtcdsp=enabled "-Dcpp_link_args=-Wl,-rpath,$PWD/apm/lib"
meson compile -C gst-build --jobs 4 gstwebrtcdsp
install -D gst-build/ext/webrtcdsp/libgstwebrtcdsp.so plugins/libgstwebrtcdsp.so
