# syntax=docker/dockerfile:1
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/ledgerd ./cmd/ledgerd

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ledgerd /ledgerd
VOLUME ["/data"]
EXPOSE 8080
ENTRYPOINT ["/ledgerd", "-addr", ":8080", "-data-dir", "/data"]
