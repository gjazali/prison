#!/bin/bash
# Builds the on-demand BuildKit builder microVM rootfs (`builder-arm64.ext4.gz`)
# for the macOS `apple-vz` isolator on an arm64 Linux host.
set -euo pipefail

ALPINE_VERSION="3.22.2"
ALPINE_SHA256="6bf491907b705caa5fc65773fbbc1d0954530b6c455d4446f670a4c1fdcea489"
BUILDKIT_VERSION="v0.33.1"
BUILDKIT_ARM64_SHA256="${BUILDKIT_ARM64_SHA256:-}"

output="$(realpath -m "${1:?usage: build.sh <output directory>}")"
repo_root="$(cd "$(dirname "$0")/.." && pwd)"
guest_binary="${PRISON_GUEST_BINARY:-${repo_root}/images/base/prison-guest}"

if [[ "$(uname -m)" != "aarch64" && "$(uname -m)" != "arm64" ]]; then
  echo "builder/build.sh requires an arm64 Linux host" >&2
  exit 1
fi
if [[ ! -f "${guest_binary}" ]]; then
  echo "missing ${guest_binary}; run \`make guest GUEST_GOARCH=arm64\` first" >&2
  exit 1
fi

work="$(mktemp -d "${TMPDIR:-/tmp}/prison-builder-rootfs.XXXXXX")"
cleanup() {
  sudo umount -lf "${work}/rootfs/proc" 2>/dev/null || true
  sudo rm -rf "${work}"
}
trap cleanup EXIT

mkdir -p "${work}/rootfs" "${work}/bk" "${output}"
cache="${BUILDER_WORK_DIRECTORY:-${HOME}/.cache/prison-builder}"
mkdir -p "${cache}"

alpine_archive="alpine-minirootfs-${ALPINE_VERSION}-aarch64.tar.gz"
if [[ ! -f "${cache}/${alpine_archive}" ]]; then
  minor="${ALPINE_VERSION%.*}"
  curl -fsSL --retry 3 -o "${cache}/${alpine_archive}.partial" \
    "https://dl-cdn.alpinelinux.org/alpine/v${minor}/releases/aarch64/${alpine_archive}"
  mv "${cache}/${alpine_archive}.partial" "${cache}/${alpine_archive}"
fi
if [[ -n "${ALPINE_SHA256}" ]]; then
  echo "${ALPINE_SHA256}  ${cache}/${alpine_archive}" | sha256sum -c --quiet -
fi

bk_archive="buildkit-${BUILDKIT_VERSION}.linux-arm64.tar.gz"
if [[ ! -f "${cache}/${bk_archive}" ]]; then
  if [[ -z "${BUILDKIT_ARM64_SHA256}" ]]; then
    release_json="$(curl -fsSL --retry 3 \
      "https://api.github.com/repos/moby/buildkit/releases/tags/${BUILDKIT_VERSION}")"
    BUILDKIT_ARM64_SHA256="$(printf '%s' "${release_json}" | jq -er \
      --arg name "${bk_archive}" \
      '.assets[] | select(.name == $name) | .digest | ltrimstr("sha256:")')"
  fi
  curl -fsSL --retry 3 -o "${cache}/${bk_archive}.partial" \
    "https://github.com/moby/buildkit/releases/download/${BUILDKIT_VERSION}/${bk_archive}"
  echo "${BUILDKIT_ARM64_SHA256}  ${cache}/${bk_archive}.partial" | sha256sum -c --quiet -
  mv "${cache}/${bk_archive}.partial" "${cache}/${bk_archive}"
elif [[ -n "${BUILDKIT_ARM64_SHA256}" ]]; then
  echo "${BUILDKIT_ARM64_SHA256}  ${cache}/${bk_archive}" | sha256sum -c --quiet -
fi

sudo tar -xzf "${cache}/${alpine_archive}" -C "${work}/rootfs"
sudo cp /etc/resolv.conf "${work}/rootfs/etc/resolv.conf"
sudo mount -t proc proc "${work}/rootfs/proc"
sudo chroot "${work}/rootfs" /sbin/apk add --no-cache \
  blkid ca-certificates crun e2fsprogs fuse-overlayfs iproute2 iptables runc
sudo umount "${work}/rootfs/proc"
sudo rm -f "${work}/rootfs/etc/resolv.conf"

tar -xzf "${cache}/${bk_archive}" -C "${work}/bk"
sudo install -d -m 0755 "${work}/rootfs/usr/local/bin"
sudo install -m 0755 "${work}/bk/bin/buildkitd" "${work}/rootfs/usr/local/bin/buildkitd"
sudo install -m 0755 "${work}/bk/bin/buildctl" "${work}/rootfs/usr/local/bin/buildctl"
sudo install -m 0755 "${guest_binary}" "${work}/rootfs/usr/local/bin/prison-guest"

sudo tee "${work}/rootfs/usr/local/bin/prison-builder" >/dev/null <<'EOF'
#!/bin/sh
set -eu
export PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

ip link set eth0 up
udhcpc -i eth0 -n -q -t 15 -T 2

mkdir -p /var/lib/buildkit /run/buildkit
if [ -b /dev/vdc ]; then
  if ! blkid /dev/vdc >/dev/null 2>&1; then
    mkfs.ext4 -q -F /dev/vdc
  fi
  mount -t ext4 -o noatime /dev/vdc /var/lib/buildkit
fi

exec buildkitd \
  --addr unix:///run/buildkit/buildkitd.sock \
  --root /var/lib/buildkit \
  --oci-worker=true \
  --containerd-worker=false
EOF
sudo chmod 0755 "${work}/rootfs/usr/local/bin/prison-builder"

raw_disk="${work}/builder-arm64.ext4"
truncate -s 512M "${raw_disk}"
sudo mkfs.ext4 -q -F -d "${work}/rootfs" "${raw_disk}"
gzip -9 -n -c "${raw_disk}" > "${output}/builder-arm64.ext4.gz"
(cd "${output}" && sha256sum builder-arm64.ext4.gz > builder-arm64.ext4.gz.sha256)
echo "wrote ${output}/builder-arm64.ext4.gz"
