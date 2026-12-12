ARG PRISON_BASE
FROM ${PRISON_BASE}

ARG KIRO_VERSION=latest
ARG KIRO_RELEASES=https://prod.download.cli.kiro.dev/stable

RUN set -eu \
  && case "$(dpkg --print-architecture)" in \
       amd64) triple=x86_64-unknown-linux-musl ;; \
       arm64) triple=aarch64-unknown-linux-musl ;; \
       *) echo "unsupported architecture" >&2; exit 1 ;; \
     esac \
  && if [ "${KIRO_VERSION}" = latest ]; then \
       manifest="$(curl -fsSL "${KIRO_RELEASES}/latest/manifest.json")"; \
       package="$(printf '%s' "${manifest}" | jq -er --arg triple "${triple}" \
         '.packages[] | select(.targetTriple == $triple and .fileType == "tarGz")')"; \
     else \
       version="${KIRO_VERSION#v}"; \
       index="$(curl -fsSL "${KIRO_RELEASES}/index.json")"; \
       package="$(printf '%s' "${index}" | jq -er \
         --arg version "${version}" --arg triple "${triple}" \
         '.versions[] | select(.version == $version) | .packages[] | select(.targetTriple == $triple and .fileType == "tarGz")')"; \
     fi \
  && download="$(printf '%s' "${package}" | jq -er .download)" \
  && checksum="$(printf '%s' "${package}" | jq -er .sha256)" \
  && curl -fsSL -o /tmp/kirocli.tar.gz "${KIRO_RELEASES}/${download}" \
  && printf '%s  /tmp/kirocli.tar.gz\n' "${checksum}" | sha256sum -c - \
  && tar -xzf /tmp/kirocli.tar.gz -C /tmp kirocli/bin \
  && for binary in /tmp/kirocli/bin/*; do \
       install -m 0755 "${binary}" "/usr/local/bin/$(basename "${binary}")"; \
     done \
  && rm -rf /tmp/kirocli.tar.gz /tmp/kirocli
