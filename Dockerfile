# Livetrain — container image for Cloud Run.
#
# Two stages: build the static Go binary, then copy it and the frontend into a
# distroless base. The frontend is *not* embedded in the binary (go:embed cannot
# reach out of server/ into web/), so the runtime stage carries web/ beside the
# binary and the server finds it there.

FROM golang:1.26-alpine AS build
WORKDIR /src

# Livetrain is stdlib-only, so this layer is cached unless the module file
# itself changes. Keep it before the sources for that reason.
COPY go.mod ./
RUN go mod download

COPY server/ ./server/
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/livetrain ./server

# Run the tests in the image build, so a broken commit cannot be deployed.
RUN go test ./...


# distroless/static carries CA certificates (needed to reach the upstream feed
# over TLS) and nothing else: no shell, no package manager.
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app

COPY --from=build /out/livetrain /app/livetrain
COPY web /app/web

# Documentation only: Cloud Run injects $PORT and the server reads it.
EXPOSE 8080

ENTRYPOINT ["/app/livetrain"]
