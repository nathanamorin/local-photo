# Static, CGO-free Go binaries (server + CLI) on distroless, non-root (65532).
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/local-photo-server ./cmd/server \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/local-photo ./cmd/local-photo \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/local-photo-server /local-photo-server
# The CLI is included for `kubectl exec` convenience; normally install it on
# the machine that has the photos (see README).
COPY --from=build /out/local-photo /local-photo
COPY --from=build --chown=65532:65532 /out/data /data
ENV LOCAL_PHOTO_DATA_DIR=/data
EXPOSE 8080 8081 9090
USER 65532:65532
ENTRYPOINT ["/local-photo-server"]
