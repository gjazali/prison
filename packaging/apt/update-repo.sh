#!/usr/bin/env bash
# Updates a GitHub Pages APT repository with new .deb packages, retains the
# latest N versions per architecture for the target package, regenerates APT
# metadata, and signs Release / InRelease with GPG.
#
# Environment variables:
#   APT_GPG_PRIVATE_KEY  Required. ASCII-armored GPG private key.
#   APT_GPG_PASSPHRASE   Optional. Passphrase for the GPG private key.
#   KEEP_RELEASES        Optional. Number of versions to retain per arch (default: 5).
#   PACKAGE_NAME         Optional. Package name to prune (default: prison).
#   SUITE                Optional. APT suite/codename (default: stable).
#   COMPONENT            Optional. APT component (default: main).
#   ORIGIN               Optional. Release Origin/Label (default: jazali).
#
# Usage:
#   packaging/apt/update-repo.sh <apt-repo-dir> <deb-file> [<deb-file> ...]

set -euo pipefail

if [[ $# -lt 2 ]]; then
  echo "usage: $0 <apt-repo-dir> <deb-file> [<deb-file> ...]" >&2
  exit 1
fi

repo_dir="$(realpath "$1")"
shift
deb_files=("$@")

: "${APT_GPG_PRIVATE_KEY:?APT_GPG_PRIVATE_KEY must be set}"
keep_releases="${KEEP_RELEASES:-5}"
package_name="${PACKAGE_NAME:-prison}"
suite="${SUITE:-stable}"
component="${COMPONENT:-main}"
origin="${ORIGIN:-jazali}"
pool_subdir="pool/${component}/${package_name:0:1}/${package_name}"

for tool in dpkg dpkg-deb dpkg-scanpackages apt-ftparchive gpg gzip python3; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "missing required tool: $tool" >&2
    exit 1
  fi
done

gnupg_home="$(mktemp -d)"
chmod 700 "$gnupg_home"
trap 'rm -rf "$gnupg_home"' EXIT
export GNUPGHOME="$gnupg_home"

gpg_passphrase_args=()
if [[ -n "${APT_GPG_PASSPHRASE:-}" ]]; then
  passphrase_file="$gnupg_home/passphrase"
  (umask 077 && printf '%s' "$APT_GPG_PASSPHRASE" > "$passphrase_file")
  gpg_passphrase_args=(--pinentry-mode loopback --passphrase-file "$passphrase_file")
fi

printf '%s\n' "$APT_GPG_PRIVATE_KEY" | gpg --batch "${gpg_passphrase_args[@]}" --import

key_fpr="$(gpg --list-secret-keys --with-colons | awk -F: '$1 == "fpr" { print $10; exit }')"
if [[ -z "$key_fpr" ]]; then
  echo "failed to determine imported GPG secret key fingerprint" >&2
  exit 1
fi

gpg_sign_args=(--batch --yes --digest-algo SHA256 --local-user "$key_fpr" "${gpg_passphrase_args[@]}")

mkdir -p "$repo_dir/$pool_subdir"
touch "$repo_dir/.nojekyll"

# Export the signing public key so GitHub Pages always serves an up-to-date keyring.
gpg --batch --yes --export "$key_fpr" > "$repo_dir/archive-keyring.gpg"
gpg --batch --yes --armor --export "$key_fpr" > "$repo_dir/archive-keyring.asc"

# Copy new .deb packages into the pool.
for deb in "${deb_files[@]}"; do
  if [[ ! -f "$deb" ]]; then
    echo "package file not found: $deb" >&2
    exit 1
  fi
  cp -f "$deb" "$repo_dir/$pool_subdir/$(basename "$deb")"
done

# Prune older releases of this package, keeping the latest KEEP_RELEASES per architecture.
python3 - "$repo_dir/$pool_subdir" "$package_name" "$keep_releases" <<'PY'
import functools
import os
import subprocess
import sys

pool_dir, package_name, keep_str = sys.argv[1], sys.argv[2], sys.argv[3]
keep = int(keep_str)
if keep < 1:
    sys.exit("KEEP_RELEASES must be >= 1")

by_arch: dict[str, list[tuple[str, str]]] = {}
for entry in sorted(os.listdir(pool_dir)):
    if not entry.endswith(".deb"):
        continue
    path = os.path.join(pool_dir, entry)
    out = subprocess.check_output(
        ["dpkg-deb", "-f", path, "Package", "Version", "Architecture"],
        text=True,
    )
    fields: dict[str, str] = {}
    for line in out.splitlines():
        if ":" in line:
            k, v = line.split(":", 1)
            fields[k.strip()] = v.strip()
    if fields.get("Package") != package_name:
        continue
    arch = fields["Architecture"]
    version = fields["Version"]
    by_arch.setdefault(arch, []).append((version, path))

def cmp_versions(a: tuple[str, str], b: tuple[str, str]) -> int:
    va, vb = a[0], b[0]
    if va == vb:
        return 0
    res = subprocess.run(["dpkg", "--compare-versions", va, "gt", vb])
    return -1 if res.returncode == 0 else 1

for arch, items in by_arch.items():
    items.sort(key=functools.cmp_to_key(cmp_versions))
    for version, path in items[keep:]:
        print(f"Pruning old package {os.path.basename(path)} ({arch}, {version})")
        os.remove(path)
PY

# Discover all architectures present in pool/<component> (always include amd64 and arm64).
mapfile -t arches < <(
  {
    printf '%s\n' amd64 arm64
    while IFS= read -r -d '' deb; do
      dpkg-deb -f "$deb" Architecture
    done < <(find "$repo_dir/pool/$component" -type f -name '*.deb' -print0)
  } | grep -v '^all$' | sort -u
)

cd "$repo_dir"

dist_dir="dists/${suite}"
rm -f "${dist_dir}/Release" "${dist_dir}/Release.gpg" "${dist_dir}/InRelease"

for arch in "${arches[@]}"; do
  bin_dir="${dist_dir}/${component}/binary-${arch}"
  mkdir -p "$bin_dir"
  dpkg-scanpackages --multiversion --arch "$arch" "pool/${component}" > "${bin_dir}/Packages"
  gzip -9 -n -k -f "${bin_dir}/Packages"
done

tmp_release="$gnupg_home/Release"
apt-ftparchive \
  -o "APT::FTPArchive::Release::Origin=${origin}" \
  -o "APT::FTPArchive::Release::Label=${origin}" \
  -o "APT::FTPArchive::Release::Suite=${suite}" \
  -o "APT::FTPArchive::Release::Codename=${suite}" \
  -o "APT::FTPArchive::Release::Architectures=${arches[*]}" \
  -o "APT::FTPArchive::Release::Components=${component}" \
  -o "APT::FTPArchive::Release::Description=APT repository for ${origin} projects" \
  release "${dist_dir}" > "${tmp_release}"
mv "${tmp_release}" "${dist_dir}/Release"

gpg "${gpg_sign_args[@]}" --armor --detach-sign \
  --output "${dist_dir}/Release.gpg" "${dist_dir}/Release"

gpg "${gpg_sign_args[@]}" --clearsign \
  --output "${dist_dir}/InRelease" "${dist_dir}/Release"
