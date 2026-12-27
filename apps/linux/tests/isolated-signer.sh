#!/bin/sh
set -eu
scratch=$(mktemp -d "${TMPDIR:-/tmp}/metiq-secret-test.XXXXXX")
trap 'rm -rf -- "$scratch"' EXIT HUP INT TERM
unset DBUS_SESSION_BUS_ADDRESS DBUS_SESSION_BUS_PID GNOME_KEYRING_CONTROL SSH_AUTH_SOCK
export HOME="$scratch/home" XDG_CONFIG_HOME="$scratch/config" XDG_DATA_HOME="$scratch/data"
export XDG_CACHE_HOME="$scratch/cache" XDG_STATE_HOME="$scratch/state" XDG_RUNTIME_DIR="$scratch/run"
umask 077
mkdir -p "$HOME" "$XDG_CONFIG_HOME" "$XDG_DATA_HOME" "$XDG_CACHE_HOME" "$XDG_STATE_HOME" "$XDG_RUNTIME_DIR"
# These fixtures only use local files. Do not let GIO mount GVfs under the
# private runtime directory while the EXIT trap is removing it.
export GIO_USE_VFS=local
export METIQ_PRIVATE_SIGNER_TEST=1
if [ "$3" = dbus ]; then
    # A private, activation-free bus (including on Darwin's launchd-based D-Bus).
    cat > "$scratch/bus.conf" <<'EOF'
<busconfig>
  <type>session</type>
  <listen>unix:tmpdir=/tmp</listen>
  <auth>EXTERNAL</auth>
  <policy context="default">
    <allow send_destination="*"/>
    <allow receive_sender="*"/>
    <allow own="*"/>
  </policy>
</busconfig>
EOF
    "$1" --config-file="$scratch/bus.conf" -- "$2" "$3"
else
    # The private Linux bus activates only the Secret Service used by this fixture.
    "$1" -- "$2" "$3"
fi
