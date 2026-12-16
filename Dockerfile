ARG GOLANGCI_LINT_VERSION=v2.14.0
# SHA256 of golangci-lint-${GOLANGCI_LINT_VERSION#v}-linux-amd64.tar.gz from the upstream checksums file.
# Update whenever GOLANGCI_LINT_VERSION changes.
ARG GOLANGCI_LINT_SHA256=ab90aeb7b066f92a33415b638a50fe5344bbb75a0d32ad30cc248d88f81032ab
# renovate: datasource=npm depName=npm
ARG NPM_VERSION=11.21.3
# renovate: datasource=pypi depName=semgrep
ARG SEMGREP_VERSION=1.187.0

# Pinned to Alpine 3.24 because the nodejs/npm installs below need Node 24.
# Alpine 3.25 only ships nodejs 26 and npm 12, so 'nodejs=~24' cannot resolve there.
# TODO: move to Alpine 3.25 and Node 26 (here and in the release workflows), then drop the alpine3.24 suffix.
FROM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS go-base

FROM go-base AS go-tools

# govulncheck is a tool directive in go.mod, so its version and its
# dependencies come from go.mod and go.sum.
WORKDIR /src
COPY go.mod go.sum ./
RUN GOTOOLCHAIN=local CGO_ENABLED=0 go build -ldflags "-s -w" -o /go/bin/govulncheck golang.org/x/vuln/cmd/govulncheck
COPY scripts/govulncheck-probe.sh /tmp/govulncheck-probe.sh
RUN sh /tmp/govulncheck-probe.sh /go/bin/govulncheck

# gosec is also a tool directive in go.mod, so it is built with this image's Go
# toolchain and the x/net and other versions go.mod pins, instead of the
# prebuilt release binary.
RUN GOSEC_VERSION="$(go list -m -f '{{.Version}}' github.com/securego/gosec/v2)" && \
    GOTOOLCHAIN=local CGO_ENABLED=0 go build \
      -ldflags "-s -w -X main.Version=${GOSEC_VERSION#v} -X main.GitTag=${GOSEC_VERSION}" \
      -o /go/bin/gosec github.com/securego/gosec/v2/cmd/gosec

FROM go-base AS builder

ARG GOLANGCI_LINT_VERSION
ARG GOLANGCI_LINT_SHA256
ARG SEMGREP_VERSION

WORKDIR /go/src/github.com/grafana/plugin-validator
ADD . /go/src/github.com/grafana/plugin-validator

# nodejs/npm are required by the reactcompat analyzer (npx @grafana/react-detect).
# Pinned to Node 24.x to match the version used in release workflows. Fuzzy pin
# (=~24) because Alpine drops old package revisions from its repo, so an exact
# pin breaks every time Alpine bumps nodejs within the branch.
RUN apk add --no-cache git ca-certificates curl python3 python3-dev py3-pip clamav 'nodejs=~24' npm
RUN update-ca-certificates
RUN freshclam

# Split into separate layers so each network operation is independently
# cacheable and surfaces its own failure (instead of being lost in a 4-in-1 step).
RUN git clone https://github.com/magefile/mage --depth 1 && \
    cd mage && \
    go run bootstrap.go

# Install golangci-lint by downloading the binary directly + verifying the sha256.
# The upstream install.sh has had recurring checksum-validation bugs; downloading
# the tarball ourselves is more reliable.
RUN set -eux; \
    VER="${GOLANGCI_LINT_VERSION#v}"; \
    curl -sSfL "https://github.com/golangci/golangci-lint/releases/download/${GOLANGCI_LINT_VERSION}/golangci-lint-${VER}-linux-amd64.tar.gz" -o /tmp/golangci-lint.tar.gz; \
    echo "${GOLANGCI_LINT_SHA256}  /tmp/golangci-lint.tar.gz" | sha256sum -c; \
    tar -xzf /tmp/golangci-lint.tar.gz -C /tmp; \
    mv "/tmp/golangci-lint-${VER}-linux-amd64/golangci-lint" "$(go env GOPATH)/bin/golangci-lint"; \
    rm -rf /tmp/golangci-lint.tar.gz "/tmp/golangci-lint-${VER}-linux-amd64"

COPY --from=go-tools /go/bin/govulncheck /go/bin/gosec /usr/local/bin/

RUN python3 -m pip install semgrep==${SEMGREP_VERSION} --ignore-installed --break-system-packages

RUN mage -v build:lint

RUN mage -v build:ci

FROM go-base

ARG NPM_VERSION
ARG SEMGREP_VERSION

# govulncheck source mode shells out to the Go command to load packages.
# Use the base image's own pinned toolchain (/usr/local/go/bin) rather than
# apk's `go` package, which floats to whatever version is current in Alpine's
# repo and can drift ahead of the toolchain govulncheck was built with,
# causing "source-processing packages" / "go list" version-mismatch failures.
ENV PATH="/usr/local/go/bin:${PATH}"
# apk upgrade picks up Alpine security fixes for packages that come with the
# base image (zlib, busybox). Alpine's npm package is swapped for a pinned npm
# so its bundled dependencies (tar and others) follow NPM_VERSION. The C
# toolchain, Python headers and pip are only kept while semgrep installs, and
# binutils strips the debug symbols from semgrep-core before it goes.
RUN apk upgrade --no-cache && \
    apk add --no-cache git ca-certificates curl python3 clamav 'nodejs=~24' npm && \
    npm install -g --no-fund --no-audit "npm@${NPM_VERSION}" && \
    apk del npm && \
    rm -rf /root/.npm && \
    apk add --no-cache --virtual .semgrep-build alpine-sdk python3-dev py3-pip && \
    python3 -m pip install semgrep==${SEMGREP_VERSION} --ignore-installed --break-system-packages --no-cache-dir --no-compile && \
    find /usr/lib/python3* -path '*/semgrep/bin/semgrep-core' -type f -exec strip {} + && \
    apk del .semgrep-build
RUN update-ca-certificates
RUN freshclam

COPY --from=go-tools /go/bin/govulncheck /go/bin/gosec /usr/local/bin/


WORKDIR /app
COPY --from=builder /go/src/github.com/grafana/plugin-validator/bin/linux_amd64/plugincheck2 bin/linux_amd64/plugincheck2
COPY --from=builder /go/src/github.com/grafana/plugin-validator/config config
ENTRYPOINT ["/app/bin/linux_amd64/plugincheck2"]
