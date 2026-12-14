#!/bin/sh
set -e

if [ "$1" = "configure" ] && [ -z "${2:-}" ]; then
  cat <<'EOF'
Prison on Linux requires KVM (/dev/kvm), Firecracker, BuildKit,
nfs-kernel-server, and nftables. Run `prison doctor` to check your setup.
EOF
fi
