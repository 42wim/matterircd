FROM alpine:edge AS builder
WORKDIR /src

RUN apk add --no-cache go git gcc musl-dev
COPY . .
RUN CGO_ENABLED=1 go build -mod=vendor -trimpath -tags goolm \
    -ldflags "-s -w -X main.githash=$(git log --pretty=format:'%h' -n 1)" \
    -o /bin/matterircd .

FROM alpine:edge
RUN apk add --no-cache ca-certificates
COPY --from=builder /bin/matterircd /bin/matterircd
ENTRYPOINT ["/bin/matterircd"]
