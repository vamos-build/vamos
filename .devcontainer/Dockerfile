FROM fedora:45

# - useful dev tools
# - build dependencies
# - VS Code server dependencies
# - Kubernetes tools for the Helm chart: kubectl matches the node image of kind's release
# - headless Chromium, which renders Mermaid diagrams for mmdc, below
RUN dnf -y install \
    btrfs-progs-devel \
    buildah \
    chromium-headless \
    containers-common \
    docker-cli \
    docker-compose \
    file \
    findutils \
    gh \
    git \
    golang \
    gpgme-devel \
    gzip \
    helm \
    jq \
    kind \
    kubernetes1.37-client \
    less \
    netavark \
    nodejs26 \
    nodejs26-npm \
    openssh-clients \
    pnpm \
    procps-ng \
    python3 \
    ShellCheck \
    tar \
    tree \
    unzip \
    uv \
    which \
    zip \
 && dnf clean all

RUN git config --system credential.https://github.com.helper '!gh auth git-credential'

# Perfetto's trace processor, to query the traces that `vamos --trace` writes, by SQL.
RUN case "$(uname -m)" in \
      x86_64) arch=amd64 sum=7deb8c2572c6ae7ec80cd719d388041079827b0c44a1659694d5d88faa4f501e ;; \
      aarch64) arch=arm64 sum=8f59e2cf7197c8de388ab4765a650eaf1774a405b1753c54a9741910b6f11350 ;; \
      *) echo "no trace_processor_shell for $(uname -m)" >&2; exit 1 ;; \
    esac \
 && curl -fsSL -o /tmp/perfetto.zip \
      "https://github.com/google/perfetto/releases/download/v59.1/linux-$arch.zip" \
 && echo "$sum  /tmp/perfetto.zip" | sha256sum -c - \
 && unzip -j /tmp/perfetto.zip "linux-$arch/trace_processor_shell" -d /usr/local/bin \
 && chmod 755 /usr/local/bin/trace_processor_shell \
 && rm /tmp/perfetto.zip

# OpenSpec's standalone build, which runs without Node.js, for the change proposals under openspec/.
RUN case "$(uname -m)" in \
      x86_64) arch=x64 sum=eb3dd48f337afe0af23747bd2b7803c185ff53e69994c56da247ec9512234413 ;; \
      aarch64) arch=arm64 sum=c70fc5f9c982caddbbb0e4c9d51739c40879c7f82c26d3f0096d7b8e525e1d20 ;; \
      *) echo "no openspec for $(uname -m)" >&2; exit 1 ;; \
    esac \
 && curl -fsSL -o /tmp/openspec.tar.gz \
      "https://github.com/Fission-AI/OpenSpec/releases/download/v1.17.0/openspec-linux-$arch.tar.gz" \
 && echo "$sum  /tmp/openspec.tar.gz" | sha256sum -c - \
 && tar -xzf /tmp/openspec.tar.gz -C /usr/local/bin openspec \
 && rm /tmp/openspec.tar.gz

# golangci-lint, which scripts/check runs: go vet, gofmt and the linters that .golangci.yml enables.
# Its build's Go must be at least go.mod's, which `golangci-lint version` reports.
RUN case "$(uname -m)" in \
      x86_64) arch=amd64 sum=9b7fe6a6bf6334b98decf8d86b11415ea7889afdabdd1959fdce23af2a9ebcea ;; \
      aarch64) arch=arm64 sum=b4d8f17068b35ee6060cc2f69a16fb48740d706fbba81661c318649c114a6998 ;; \
      *) echo "no golangci-lint for $(uname -m)" >&2; exit 1 ;; \
    esac \
 && curl -fsSL -o /tmp/golangci-lint.tar.gz \
      "https://github.com/golangci/golangci-lint/releases/download/v2.15.0/golangci-lint-2.15.0-linux-$arch.tar.gz" \
 && echo "$sum  /tmp/golangci-lint.tar.gz" | sha256sum -c - \
 && tar -xzf /tmp/golangci-lint.tar.gz -C /usr/local/bin --strip-components=1 \
      "golangci-lint-2.15.0-linux-$arch/golangci-lint" \
 && rm /tmp/golangci-lint.tar.gz

# buildifier, which formats and lints BUILD and .star files with .buildifier.json and .buildifier-tables.json,
# for the bazelbuild.vscode-bazel extension and scripts/check.
# check.yml and the root BUILD's buildifier-tools install the same version.
# Its module has no /v10 path, so `go install` can't fetch a release: take the release's binary.
RUN case "$(uname -m)" in \
      x86_64) arch=amd64 sum=470844069d710d0b7740e55007071c63e4d00be89a833dce5d1a91790e84dc28 ;; \
      aarch64) arch=arm64 sum=e33b41bdb36eca5dfa69647333f4f148272654b98cddcea12f38fac5ec0a00ff ;; \
      *) echo "no buildifier for $(uname -m)" >&2; exit 1 ;; \
    esac \
 && curl -fsSL -o /usr/local/bin/buildifier \
      "https://github.com/bazel-contrib/buildtools/releases/download/v10.2.0/buildifier-linux-$arch" \
 && echo "$sum  /usr/local/bin/buildifier" | sha256sum -c - \
 && chmod 755 /usr/local/bin/buildifier

# Tools with no Fedora package:
# - kubeconform, to check rendered Helm manifests against the Kubernetes schemas
# - actionlint, to check the release and check workflows
# - govulncheck, which scripts/check runs, to find known vulnerabilities that Vamos's code reaches
RUN GOBIN=/usr/local/bin GOMODCACHE=/tmp/gomodcache GOCACHE=/tmp/gocache \
      go install github.com/yannh/kubeconform/cmd/kubeconform@v0.8.0 \
 && GOBIN=/usr/local/bin GOMODCACHE=/tmp/gomodcache GOCACHE=/tmp/gocache \
      go install github.com/rhysd/actionlint/cmd/actionlint@v1.7.12 \
 && GOBIN=/usr/local/bin GOMODCACHE=/tmp/gomodcache GOCACHE=/tmp/gocache \
      go install golang.org/x/vuln/cmd/govulncheck@v1.10.0 \
 && rm -rf /tmp/gomodcache /tmp/gocache

# markdownlint-cli2, the engine behind the davidanson.vscode-markdownlint extension, to report the same
# Markdown problems at the command line.
# Mermaid's CLI, mmdc, to render the diagrams in Markdown, such as docs/developer's, to images for review.
# Puppeteer drives Fedora's headless Chromium rather than downloading its own, with Chromium's sandbox off,
# since Chromium won't start as root with it on; the wrapper gives mmdc both through a Puppeteer config.
# min-release-age takes dependencies at least two weeks old, as the repository's npm projects do.
RUN PUPPETEER_SKIP_DOWNLOAD=1 npm install -g --min-release-age=14 --no-fund --no-audit \
      markdownlint-cli2@0.24.2 @mermaid-js/mermaid-cli@12.2.0 puppeteer@25.18.1 \
 && printf '%s\n' '{ "executablePath": "/usr/lib64/chromium-browser/headless_shell", "args": ["--no-sandbox"] }' \
      > /usr/local/etc/mmdc-puppeteer.json \
 && rm -f /usr/local/bin/mmdc \
 && printf '%s\n' '#!/bin/sh' \
      'exec node /usr/local/lib/node_modules/@mermaid-js/mermaid-cli/src/cli.js -p /usr/local/etc/mmdc-puppeteer.json "$@"' \
      > /usr/local/bin/mmdc \
 && chmod 755 /usr/local/bin/mmdc

# Coding agents, which update themselves in ~/.local/bin, and the Dosu CLI, which npm installs globally.
# Their installers append PATH lines to .bashrc or .bash_profile; restore both, and set PATH once instead,
# for every process rather than only interactive shells.
# Fedora's .bashrc adds ~/.local/bin and ~/bin unless PATH already starts with them, so it starts with both.
# Then install herdr's Claude, Codex and Antigravity integrations, and skip its first-run onboarding, which would ask
# for them. herdr installs a hook only into an existing agent config directory, which Antigravity creates only on first
# run. Panes start bash, since herdr falls back from an unset $SHELL to /bin/sh.
ENV PATH=/root/.local/bin:/root/bin:$PATH
RUN cp /root/.bashrc /root/.bash_profile /tmp/ \
 && curl -LfsS https://antigravity.google/cli/install.sh | bash \
 && curl -LfsS https://claude.ai/install.sh | bash \
 && curl -LfsS https://chatgpt.com/codex/install.sh | bash \
 && curl -LfsS https://herdr.dev/install.sh | bash \
 && curl -fsSL https://cli.dosu.dev/install | sh \
 && mv /tmp/.bashrc /tmp/.bash_profile /root/ \
 && mkdir -p /root/.claude /root/.codex /root/.gemini/config /root/.config/herdr \
 && herdr integration install claude \
 && herdr integration install codex \
 && herdr integration install antigravity-cli \
 && printf '%s\n' 'onboarding = false' '' '[terminal]' 'default_shell = "/bin/bash"' > /root/.config/herdr/config.toml

# Run build steps with chroot isolation, so no OCI runtime is needed.
ENV BUILDAH_ISOLATION=chroot

# Container storage must not live on the container's own overlay filesystem.
# Fedora's default storage.conf uses kernel overlayfs, not fuse-overlayfs.
VOLUME /var/lib/containers
