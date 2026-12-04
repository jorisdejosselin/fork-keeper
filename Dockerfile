FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4-alpine3.24 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/fork-keeper ./cmd/fork-keeper

FROM docker.io/library/alpine:3.24.4
RUN apk add --no-cache ca-certificates
COPY --from=build /out/fork-keeper /usr/local/bin/fork-keeper
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/fork-keeper"]
