#!/usr/bin/env bash
# Builds the two standalone Windows zips into dist/:
#   FlyLan-agent-<ver>.zip   flylan-agent.exe + ffmpeg.exe + install/uninstall
#   FlyLan-server-<ver>.zip  flylan-server.exe + start-server
# FFMPEG_EXE defaults to third_party/ffmpeg/ffmpeg.exe.
set -euo pipefail
cd "$(dirname "$0")/.."
FFMPEG_EXE=${FFMPEG_EXE:-third_party/ffmpeg/ffmpeg.exe}
ver=$(sed -n 's/.*"version": *"\([^"]*\)".*/\1/p' packages/fly.lan/manifest.json | head -n1)
out=dist
rm -rf "$out/agent" "$out/server"
mkdir -p "$out/agent" "$out/server"
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -H windowsgui -X github.com/flybutter443/FlyLan/internal/agent.Version=$ver" -o "$out/agent/flylan-agent.exe" ./cmd/flylan-agent
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$out/server/flylan-server.exe" ./cmd/flylan-server
cp "$FFMPEG_EXE" "$out/agent/ffmpeg.exe"
cp windows/agent/* "$out/agent/"
cp windows/server/* "$out/server/"
rm -f "$out/FlyLan-agent-$ver.zip" "$out/FlyLan-server-$ver.zip"
zipdir() { python3 -I -c '
import os, sys, zipfile
src, dst = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(dst, "w", zipfile.ZIP_DEFLATED, compresslevel=9) as z:
    for n in sorted(os.listdir(src)):
        z.write(os.path.join(src, n), n)
' "$1" "$2"; }
zipdir "$out/agent" "$out/FlyLan-agent-$ver.zip"
zipdir "$out/server" "$out/FlyLan-server-$ver.zip"
ls -la "$out"/*.zip
