# One image for everything: `orchd orchestrator` on the Pi, `orchd agent` on every machine.
# Multi-arch: docker buildx build --platform linux/arm64,linux/amd64 -t git.home/alim/orchd:latest --push .
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY ui ./ui
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/orchd .

FROM alpine:3.20
# nsenter: agent powers off the host; openssh: legacy ssh shutdown fallback on the orchestrator
RUN apk add --no-cache ca-certificates tzdata util-linux-misc openssh-client
COPY --from=build /out/orchd /usr/local/bin/orchd
ENTRYPOINT ["orchd"]
CMD ["agent"]
