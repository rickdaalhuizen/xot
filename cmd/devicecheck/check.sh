#!/data/data/com.termux/files/usr/bin/sh
set -eu

from=$HOME/storage/downloads/xot-device
to=$HOME/xot-device
host=api.telegram.org

# Shared storage is noexec, so the binaries run from Termux's home.
mkdir -p "$to" "$HOME/xot"
cp "$from/check-android-cgo" "$from/check-android-nocgo" "$from/check-linux-nocgo" "$to/"
cp "$from/xot" "$HOME/xot/xot"
chmod 700 "$to/check-android-cgo" "$to/check-android-nocgo" "$to/check-linux-nocgo" "$HOME/xot/xot"

set +e

run() {
	echo "\$ $*"
	"$@"
	echo "exit $?"
}

{
	date -u +%Y-%m-%dT%H:%M:%SZ
	run getprop ro.build.version.release
	run getprop ro.build.version.sdk
	run getprop ro.product.manufacturer
	run getprop ro.product.model
	run getprop ro.product.cpu.abi
	echo "termux ${TERMUX_VERSION-unset} ${TERMUX_APK_RELEASE-unset}"
	run uname -rm
	run grep -E 'MemTotal|MemAvailable' /proc/meminfo
	run sha256sum "$HOME/xot/xot" "$to/check-android-cgo" "$to/check-android-nocgo" "$to/check-linux-nocgo"
	run env GODEBUG=netdns=cgo+1 "$to/check-android-cgo" "$host"
	run env GODEBUG=netdns=cgo+1 "$to/check-android-nocgo" "$host"
	run "$to/check-linux-nocgo" "$host"
} 2>&1 | tee "$from/result.txt"
