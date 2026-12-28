FROM --platform=$BUILDPLATFORM alpine:edge AS builder
WORKDIR /src

RUN apk add --no-cache go ca-certificates-bundle

COPY go.mod go.sum ./
COPY vendor ./vendor

ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT

# Pre-compile vendored dependencies in a dedicated layer so BuildKit's
# registry cache (mode=max) preserves the Go build cache across CI runs.
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOARM=${TARGETVARIANT#v} \
    go build -mod=vendor -trimpath -tags goolm \
    github.com/matterbridge/googlechatclient \
    github.com/matterbridge/matrixclient/e2ee \
    github.com/matterbridge/matterclient \
    github.com/matterbridge/msteamsclient \
    github.com/matterbridge/rocketchatclient \
    github.com/matterbridge/slackclient \
    github.com/matterbridge/whatsappclient \
    github.com/alecthomas/chroma/v2/lexers \
    github.com/alecthomas/chroma/v2/formatters \
    github.com/alecthomas/chroma/v2/styles \
    github.com/google/gops/agent \
    github.com/mattn/go-mastodon \
    github.com/spf13/viper \
    go.etcd.io/bbolt

COPY . .

ARG GITHASH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOARM=${TARGETVARIANT#v} \
    go build -mod=vendor -trimpath -tags goolm \
    -ldflags "-s -w -X main.githash=${GITHASH}" \
    -o /bin/matterircd .

FROM alpine:edge
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /etc/ssl/cert.pem /etc/ssl/cert.pem
COPY --from=builder /bin/matterircd /bin/matterircd
ENTRYPOINT ["/bin/matterircd"]
