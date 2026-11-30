#!/bin/sh
# Builds the CCU add-on archive dist/batterywatch-ccu-<version>.tar.gz with static binaries for CCU3 (armv7),
# OpenCCU on 64-bit Raspberry Pi (arm64) and OpenCCU on x86 (amd64). The CCU installs it under
# Einstellungen → Systemsteuerung → Zusatzsoftware.
set -eu
cd "$(dirname "$0")"
VERSION=${VERSION:-$(cat VERSION)}
STAGE=dist/stage
export COPYFILE_DISABLE=1 # no macOS ._ files in the archive
rm -rf "$STAGE"
mkdir -p "$STAGE/batterywatch/bin" "$STAGE/rc.d" "$STAGE/www"
for target in arm:7:armv7 arm64::arm64 amd64::amd64; do
  goarch=${target%%:*}; rest=${target#*:}; goarm=${rest%%:*}; name=${rest#*:}
  CGO_ENABLED=0 GOOS=linux GOARCH=$goarch GOARM=$goarm go build -trimpath -buildvcs=false \
    -ldflags "-s -w -X github.com/Resolved-IT/batterywatch/connectors/ccu/internal/config.Version=$VERSION" \
    -o "$STAGE/batterywatch/bin/batterywatch-ccu-$name" ./cmd/batterywatch-ccu
done
cp addon/update_script "$STAGE/"
cp addon/rc.d/batterywatch "$STAGE/rc.d/"
cp addon/www/index.cgi "$STAGE/www/"
cp addon/register.tcl "$STAGE/"
cp README.md LICENSE "$STAGE/batterywatch/"
echo "$VERSION" > "$STAGE/batterywatch/VERSION"
if tar --version 2>/dev/null | grep -q bsdtar; then
  # macOS: no extended attributes or AppleDouble files (the CCU's BusyBox tar does not need them)
  tar -C "$STAGE" -czf "dist/batterywatch-ccu-$VERSION.tar.gz" --no-mac-metadata --no-xattrs --uid 0 --gid 0 .
else
  tar -C "$STAGE" -czf "dist/batterywatch-ccu-$VERSION.tar.gz" --owner=0 --group=0 .
fi
ls -l "dist/batterywatch-ccu-$VERSION.tar.gz"
