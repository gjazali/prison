ARG PRISON_BASE
FROM ${PRISON_BASE}

ARG CURSOR_CLI_VERSION=latest
ARG CURSOR_INSTALL_URL=https://cursor.com/install
ARG CURSOR_DOWNLOADS_BASE=https://downloads.cursor.com/lab

RUN set -eu \
  && case "$(dpkg --print-architecture)" in \
       amd64) architecture=x64 ;; \
       arm64) architecture=arm64 ;; \
       *) echo "unsupported architecture" >&2; exit 1 ;; \
     esac \
  && if [ "${CURSOR_CLI_VERSION}" = latest ]; then \
       install_script="$(curl -fsSL "${CURSOR_INSTALL_URL}")"; \
       version="$(printf '%s\n' "${install_script}" \
         | sed -n 's|.*downloads\.cursor\.com/lab/\([^/]*\)/.*|\1|p' \
         | head -n 1)"; \
       test -n "${version}"; \
     else \
       version="${CURSOR_CLI_VERSION}"; \
     fi \
  && case "${version}" in \
       ''|.|*[!A-Za-z0-9._-]*|*..*|/*) \
         echo "invalid cursor-cli version: ${version}" >&2; exit 1 ;; \
     esac \
  && install_dir="/usr/local/share/cursor-agent/versions/${version}" \
  && mkdir -p "${install_dir}" \
  && curl -fsSL "${CURSOR_DOWNLOADS_BASE}/${version}/linux/${architecture}/agent-cli-package.tar.gz" \
       | tar --strip-components=1 -xzf - -C "${install_dir}" \
  && test -x "${install_dir}/cursor-agent" \
  && ln -sf "${install_dir}/cursor-agent" /usr/local/bin/agent \
  && ln -sf "${install_dir}/cursor-agent" /usr/local/bin/cursor-agent
