# ---- build ----
FROM golang:1.26 AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Pure-Go (modernc sqlite), so CGO can stay off → a static binary.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/vsync-server ./cmd/server

# ---- run ----
FROM gcr.io/distroless/static-debian12
COPY --from=build /out/vsync-server /vsync-server
ENV SYNC_ADDR=":8080" \
    SYNC_DATA_DIR="/data"
VOLUME ["/data"]
EXPOSE 8080
ENTRYPOINT ["/vsync-server"]
