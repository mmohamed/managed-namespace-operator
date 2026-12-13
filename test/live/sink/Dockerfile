# Build the live-test callback sink image:
#   docker build -t mn-callback-sink:live -f test/live/sink/Dockerfile test/live/sink
FROM golang:1.25 AS builder
WORKDIR /src
COPY main.go .
RUN CGO_ENABLED=0 GOOS=linux go build -o sink main.go

FROM gcr.io/distroless/static:nonroot
COPY --from=builder /src/sink /sink
USER 65532:65532
ENTRYPOINT ["/sink"]
