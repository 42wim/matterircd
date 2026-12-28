FROM --platform=$BUILDPLATFORM alpine:edge AS certs
RUN apk add --no-cache --upgrade ca-certificates-bundle

FROM certs AS builder
WORKDIR /src

RUN apk add --no-cache --upgrade go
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

FROM alpine:edge AS runtime
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=certs /etc/ssl/cert.pem /etc/ssl/cert.pem
ENTRYPOINT ["/bin/matterircd"]

FROM runtime AS prebuilt
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
COPY ${TARGETOS}/${TARGETARCH}${TARGETVARIANT}/matterircd /bin/matterircd

FROM runtime
COPY --from=builder /bin/matterircd /bin/matterircd
