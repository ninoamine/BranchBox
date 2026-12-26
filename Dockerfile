FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/branchbox ./cmd/branchbox

# Has Docker's command line with Compose and Buildx, and Git.
FROM docker:29-cli
COPY --from=build /out/branchbox /usr/local/bin/branchbox
ENV BRANCHBOX_HOME=/var/lib/branchbox
EXPOSE 8080
ENTRYPOINT ["branchbox"]
CMD ["serve"]
