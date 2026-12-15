#!/usr/bin/env bash
set -euo pipefail

if [[ "$EUID" -ne 0 ]]; then
    echo "Run with: sudo bash deploy/nginx/install-api-config.sh" >&2
    exit 1
fi

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
source_config="$script_dir/api-bytevault.conf"
target_config="/etc/nginx/sites-enabled/api-bytevault"

[[ -f "$source_config" && -f "$target_config" ]] || {
    echo "Expected source config or existing API site is missing; no changes made." >&2
    exit 1
}

# Verify that the backup represents a currently valid configuration first.
nginx -t
backup="$(mktemp /etc/nginx/api-bytevault.backup.XXXXXX)"
cp -L -- "$target_config" "$backup"
echo "Backup: $backup"

# Write through the existing sites-enabled symlink instead of replacing it.
if cat -- "$source_config" > "$target_config" && nginx -t && systemctl reload nginx; then
    echo "ByteVault API path filtering enabled. Blocked probes: /var/log/nginx/bytevault-blocked.log"
else
    echo "Validation/reload failed; restoring $backup" >&2
    cat -- "$backup" > "$target_config"
    nginx -t && systemctl reload nginx
    exit 1
fi
