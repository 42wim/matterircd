FROM --platform=$BUILDPLATFORM alpine:edge AS builder
WORKDIR /src

RUN apk add --no-cache --upgrade go ca-certificates-bundle
COPY . .

ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
ARG GITHASH
RUN --mount=type=cache,id=gobuild-${TARGETOS}-${TARGETARCH}-${TARGETVARIANT},target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOARM=${TARGETVARIANT#v} \
    go build -mod=vendor -trimpath -tags goolm \
    -ldflags "-s -w -X main.githash=${GITHASH}" \
    -o /bin/matterircd .

FROM alpine:edge
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /etc/ssl/cert.pem /etc/ssl/cert.pem
COPY --from=builder /bin/matterircd /bin/matterircd
ENTRYPOINT ["/bin/matterircd"]
