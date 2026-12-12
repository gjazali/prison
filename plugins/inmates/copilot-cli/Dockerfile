ARG PRISON_BASE
FROM ${PRISON_BASE}

ARG COPILOT_VERSION=latest
ARG COPILOT_RELEASES=https://api.github.com/repos/github/copilot-cli/releases

RUN set -eu \
  && case "$(dpkg --print-architecture)" in \
       amd64) architecture=x64 ;; \
       arm64) architecture=arm64 ;; \
       *) echo "unsupported architecture" >&2; exit 1 ;; \
     esac \
  && if [ "${COPILOT_VERSION}" = latest ]; then \
       release_path=latest; \
     else \
       release_path="tags/v${COPILOT_VERSION#v}"; \
     fi \
  && release="$(curl -fsSL "${COPILOT_RELEASES}/${release_path}")" \
  && asset="copilot-linux-${architecture}.tar.gz" \
  && download="$(printf '%s' "${release}" | jq -er --arg name "${asset}" \
       '.assets[] | select(.name == $name) | .browser_download_url')" \
  && checksum="$(printf '%s' "${release}" | jq -er --arg name "${asset}" \
       '.assets[] | select(.name == $name) | .digest | ltrimstr("sha256:")')" \
  && curl -fsSL -o "/tmp/${asset}" "${download}" \
  && printf '%s  /tmp/%s\n' "${checksum}" "${asset}" | sha256sum -c - \
  && tar -xzf "/tmp/${asset}" -C /tmp copilot \
  && install -m 0755 /tmp/copilot /usr/local/bin/copilot \
  && rm -f "/tmp/${asset}" /tmp/copilot
