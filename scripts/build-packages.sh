#!/bin/sh
set -eu

# FlyButter runs workers inside an Alpine (musl) image, so the worker is a
# static linux/amd64 binary. The Windows agent and ffmpeg ride along in
# packages/fly.lan/agent/ and are handed out as a zip by the worker.
export CGO_ENABLED=0

cd "$(dirname "$0")/.."

pkg=packages/fly.lan
manifest_version=$(sed -n 's/.*"version": *"\([^"]*\)".*/\1/p' "$pkg/manifest.json" | head -n1)
code_version=$(sed -n 's/^\tpluginVersion = "\([^"]*\)"/\1/p' cmd/flylan-plugin/main.go)
if [ "$manifest_version" != "$code_version" ]; then
	printf 'fly.lan: manifest version %s, pluginVersion %s\n' "$manifest_version" "$code_version" >&2
	exit 1
fi

mkdir -p "$pkg/bin" "$pkg/agent"
GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$pkg/bin/worker" ./cmd/flylan-plugin
chmod 0755 "$pkg/bin/worker"
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w -H windowsgui -X github.com/flybutter443/FlyLan/internal/agent.Version=$manifest_version" -o "$pkg/agent/flylan-agent.exe" ./cmd/flylan-agent
cp third_party/ffmpeg/ffmpeg.exe "$pkg/agent/ffmpeg.exe"
cp windows/agent/install.ps1 windows/agent/install.bat windows/agent/uninstall.ps1 windows/agent/uninstall.bat "$pkg/agent/"
printf 'built fly.lan %s\n' "$manifest_version"
