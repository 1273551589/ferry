# The relay image is a single static binary on a scratch base: an image with a
# shell would invite running commands inside the one process that claims to know
# nothing.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# CGO off and static linking so the result runs on the NAS without a libc.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/ferry-relay ./cmd/ferry-relay

FROM scratch
# A CA bundle and a timezone are not needed: the relay holds no state and speaks
# no HTTP client side.
COPY --from=build /out/ferry-relay /ferry-relay
EXPOSE 4435/udp 4437/tcp
# The healthcheck has to be the binary itself; there is no shell to run curl in.
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD ["/ferry-relay", "healthcheck", "--addr", "127.0.0.1:4437"]
ENTRYPOINT ["/ferry-relay"]
CMD ["serve"]
