# Run from the root of scaling lightning
# docker build -t <user>/bark-client -f clients/bark/Dockerfile .

# build stage
FROM golang:1.25-bookworm AS backend-builder
WORKDIR /app
COPY go.mod .
COPY go.sum .
RUN go mod download
COPY pkg ./pkg
COPY clients/bark ./clients/bark
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bark-client ./clients/bark

# final stage
FROM debian:bookworm-slim
COPY --from=backend-builder /app/bark-client /app/
RUN useradd -ms /bin/bash bark
RUN apt-get -y update && apt-get -y --no-install-recommends install ca-certificates bash && rm -rf /var/lib/apt/lists/*;
RUN update-ca-certificates
WORKDIR /app
USER bark
ENTRYPOINT ["./bark-client"]
