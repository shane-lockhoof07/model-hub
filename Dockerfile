# Base images pinned by digest (multi-arch index): a rebuild gets the same
# bytes on amd64 and arm64. Bump deliberately.
ARG GO_IMAGE=golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280
ARG RUN_IMAGE=gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/model-hub .

# No shell, no package manager, non-root. distroless/static carries zoneinfo
# (TZ) and CA roots.
FROM ${RUN_IMAGE}
COPY --from=build /out/model-hub /model-hub
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/model-hub"]
CMD ["serve"]
