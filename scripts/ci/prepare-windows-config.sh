#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."

stage=".release/windows"

# Regenerate from scratch to avoid carrying stale configuration files.
rm -rf "$stage"
mkdir -p "$stage"

# Copy shared defaults, then replace the Windows-specific file.
cp -R conf "$stage/conf"
cp packaging/windows/conf/input.netstat/netstat.toml \
   "$stage/conf/input.netstat/netstat.toml"
