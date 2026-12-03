# syntax=docker/dockerfile:1
# Built on the runner's own platform and cross-compiled, so arm64 images
# don't need emulation.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/berth-api ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/berth-api /berth-api
ENV BERTH_HTTP_ADDR=:7778
EXPOSE 7778
USER nonroot:nonroot
ENTRYPOINT ["/berth-api"]
