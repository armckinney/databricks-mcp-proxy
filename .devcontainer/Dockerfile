FROM ghcr.io/armckinney/go:1.25.0

ARG WORKSPACE=/workspaces/databricks-mcp-proxy
ENV WORKSPACE=${WORKSPACE}
# Allow Go to automatically fetch the toolchain version declared in go.mod (1.26+)
ENV GOTOOLCHAIN=auto

# make non-interactive for build
ENV DEBIAN_FRONTEND=noninteractive

WORKDIR ${WORKSPACE}

# pre-download Go toolchain and module dependencies
COPY go.mod go.sum ./
RUN go mod download

# restore dialog for interactive use
ENV DEBIAN_FRONTEND=dialog
