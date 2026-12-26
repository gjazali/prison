#!/bin/bash
# Builds the Prison microVM guest kernel (aws-firecracker and apple-vz).
# On macOS, re-executes inside an arm64 Ubuntu 24.04 container via Docker or
# Apple Container.
set -euo pipefail

if [[ "$(uname -s)" == "Darwin" ]]; then
  repo_root="$(cd "$(dirname "$0")/.." && pwd)"
  target_arg="${1:?usage: build.sh <output directory>}"
  mkdir -p "${target_arg}"
  abs_output="$(cd "${target_arg}" && pwd)"
  rel_output="${abs_output#"${repo_root}"/}"
  if [[ "${rel_output}" == "${abs_output}" ]]; then
    echo "output directory ${abs_output} must be inside ${repo_root} on macOS" >&2
    exit 1
  fi
  cache_dir="${KERNEL_WORK_DIRECTORY:-${HOME}/.cache/prison-kernel}"
  mkdir -p "${cache_dir}"
  cpus="$(sysctl -n hw.ncpu 2>/dev/null || echo 4)"
  container_cmd=(
    /bin/bash -lc
    'apt-get update >/dev/null && apt-get install -y --no-install-recommends bc bison build-essential ca-certificates curl flex gzip libelf-dev libssl-dev xz-utils >/dev/null && KERNEL_WORK_DIRECTORY=/cache KERNEL_BUILD_DIRECTORY=/var/tmp/prison-kernel-build /src/kernel/build.sh "$1"'
    build-kernel
    "/src/${rel_output}"
  )
  if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    exec docker run --rm --platform linux/arm64 \
      -v "${repo_root}:/src" \
      -v "${cache_dir}:/cache" \
      ubuntu:24.04 "${container_cmd[@]}"
  elif command -v container >/dev/null 2>&1 && container system status >/dev/null 2>&1; then
    exec container run --rm --progress none \
      --cpus "${cpus}" --memory 4G \
      --volume "${repo_root}:/src" \
      --volume "${cache_dir}:/cache" \
      docker.io/library/ubuntu:24.04 "${container_cmd[@]}"
  else
    echo "kernel/build.sh on macOS requires a running Docker or Apple Container daemon to compile Linux" >&2
    exit 1
  fi
fi

KERNEL_VERSION="6.18.54"
KERNEL_SHA256="9df30b02dd8102bbd0be52556288ef6889ddbe7f1ddb96fbf847d0becf3eacac"
FIRECRACKER_VERSION="v1.17.0"
declare -A CONFIG_SHA256=(
  [aarch64]="35cce8e8b754a84523ca20dc068fc3f8f03a15523be36a8623bad54e11972e2a"
  [x86_64]="ba22401a0c7292a4c024ebcd10a562d4a1f1bfd2faed671406d3b159c0cf5215"
)

output="$(realpath -m "${1:?usage: build.sh <output directory>}")"
source_directory="$(cd "$(dirname "$0")" && pwd)"
architecture="$(uname -m)"
# Firecracker boots `Image` on arm64 and `vmlinux` on x86_64.
case "${architecture}" in
  aarch64) go_architecture="arm64" target="Image" ;;
  x86_64) go_architecture="amd64" target="vmlinux" ;;
  *) echo "unsupported architecture: ${architecture}" >&2; exit 1 ;;
esac
image_path="arch/arm64/boot/Image"
if [[ "${target}" == "vmlinux" ]]; then
  image_path="vmlinux"
fi

work="${KERNEL_WORK_DIRECTORY:-${HOME}/.cache/prison-kernel}"
build_dir="${KERNEL_BUILD_DIRECTORY:-${work}}"
mkdir -p "${work}" "${build_dir}" "${output}"
cd "${work}"

archive="linux-${KERNEL_VERSION}.tar.xz"
if [[ ! -f "${archive}" ]]; then
  major="${KERNEL_VERSION%%.*}"
  curl -fsSL --retry 3 -o "${archive}.partial" \
    "https://cdn.kernel.org/pub/linux/kernel/v${major}.x/${archive}"
  mv "${archive}.partial" "${archive}"
fi
echo "${KERNEL_SHA256}  ${archive}" | sha256sum -c --quiet -

config_name="microvm-kernel-ci-${architecture}-${KERNEL_VERSION%.*}.config"
config_url="https://raw.githubusercontent.com/firecracker-microvm/firecracker"
config_url+="/${FIRECRACKER_VERSION}/resources/guest_configs/${config_name}"
curl -fsSL --retry 3 -o firecracker.config "${config_url}"
echo "${CONFIG_SHA256[${architecture}]}  firecracker.config" \
  | sha256sum -c --quiet -

tree="${build_dir}/linux-${KERNEL_VERSION}"
rm -rf "${tree}"
tar -xJf "${archive}" -C "${build_dir}"
cd "${tree}"
config_fragments=("${work}/firecracker.config" "${source_directory}/prison.config")
required_files=("${source_directory}/required.config")
if [[ "${go_architecture}" == "arm64" ]]; then
  config_fragments+=("${source_directory}/prison-arm64.config")
  required_files+=("${source_directory}/required-arm64.config")
fi
KCONFIG_CONFIG=.config scripts/kconfig/merge_config.sh -m \
  "${config_fragments[@]}" >/dev/null
make olddefconfig >/dev/null

missing=0
for required_file in "${required_files[@]}"; do
  while read -r option; do
    [[ -z "${option}" ]] && continue
    if ! grep -qx "${option}" .config; then
      echo "the kernel configuration does not have ${option}" >&2
      missing=1
    fi
  done < "${required_file}"
done
if [[ "${missing}" -ne 0 ]]; then
  exit 1
fi

export KBUILD_BUILD_USER="prison" KBUILD_BUILD_HOST="prison"
export KBUILD_BUILD_TIMESTAMP="${SOURCE_DATE_EPOCH:+@${SOURCE_DATE_EPOCH}}"
export KBUILD_BUILD_TIMESTAMP="${KBUILD_BUILD_TIMESTAMP:-2026-01-01}"
make -j"$(nproc)" "${target}" >/dev/null
gzip -9 -n -c "${image_path}" > "${output}/linux-${go_architecture}.gz"
echo "${KERNEL_VERSION}" > "${output}/version"
echo "wrote ${output}/linux-${go_architecture}.gz"
