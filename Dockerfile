# Two images from one build: the operator with the platform API, the web
# console, the ops agent, the naming service and the mail server's gate
# (default target), and the loopback bridge of local cells (target bridge).
# Separate images keep operator updates from restarting app pods that carry
# the bridge. The console and the binaries are built on the build machine and
# cross-compiled for the target, so one build makes amd64 and arm64 without
# emulation (E-216).
FROM --platform=$BUILDPLATFORM node:26.13.1-trixie-slim@sha256:abe7e5a82b61a8ef67b315b85497c9e65173387ccf2f4a029248184b8e020be5 AS console
WORKDIR /src/console
COPY console/package.json console/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY api/openapi.yaml /src/api/openapi.yaml
COPY console ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.27.4-trixie@sha256:430985542100b871e108ccc00e8dcc5eef08ca14ee5825e98ebf563d8ffec4ee AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY api api
COPY catalog catalog
COPY cmd cmd
COPY deploy/deploy.go deploy/node.sh deploy/ui.sh deploy/versions.env deploy/
COPY internal internal
ARG TARGETOS TARGETARCH
# The Go build cache is keyed by the hash of every input (sources, flags,
# target): a changed file always compiles again, a cached result is only
# reused for identical inputs. The workflow keeps it between runs (E-253).
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags=-s -o /out/ ./cmd/operator ./cmd/bridge ./cmd/api ./cmd/agent ./cmd/names ./cmd/source ./cmd/hostports ./cmd/mailgate

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS bridge
COPY --from=build /out/bridge /bridge
ENTRYPOINT ["/bridge"]

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS operator
LABEL org.opencontainers.image.source=https://github.com/eigen-hq/eigen-platform \
      org.opencontainers.image.licenses=AGPL-3.0-only
COPY --from=build /out/operator /operator
COPY --from=build /out/api /api
COPY --from=build /out/agent /agent
COPY --from=build /out/names /names
COPY --from=build /out/source /source
COPY --from=build /out/hostports /hostports
COPY --from=build /out/mailgate /mailgate
COPY --from=console /src/console/dist /console
ENTRYPOINT ["/operator"]
