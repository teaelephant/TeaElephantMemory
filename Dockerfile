FROM golang:1.27.5 AS build

ARG GOPROXY
ENV \
  GO111MODULE=on \
  CGO_ENABLED=0

WORKDIR /go/src/github.com/lueurxax/teaelephantmemory/
ADD go.mod go.sum /go/src/github.com/lueurxax/teaelephantmemory/
RUN go mod download -x

ADD . .

ARG VERSION
RUN go build -v -ldflags="-w -s -X main.version=${VERSION}" -o /bin/server cmd/server/*.go

# The runtime image has no shell, compiler or Debian tools, so their
# vulnerabilities are not shipped. It includes CA certificates and tzdata.
FROM gcr.io/distroless/static-debian13

# Static pages are served from ./static, relative to the working directory.
WORKDIR /go/src/github.com/lueurxax/teaelephantmemory/
COPY --from=build /go/src/github.com/lueurxax/teaelephantmemory/static ./static
COPY --from=build /bin/server /bin/server

CMD ["/bin/server"]
