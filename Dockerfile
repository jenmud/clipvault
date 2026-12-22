# docker-compose.yml is the easy way to run this. By hand: create the first admin and sign in to Google once with:
#   docker run -it --rm -v clipvault-data:/data clipvault password
#   docker run -it --rm --env-file .env -v clipvault-data:/data -v /path/to/recordings:/recordings clipvault connect
# --env-file must not set CLIPVAULT_DATA_DIR or CLIPVAULT_RECORDINGS_DIR: they are fixed below.
FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
# templ output and app.css are committed, so no Node/templ needed here.
RUN apt-get update && apt-get install -y --no-install-recommends xz-utils && make build && install -D bin/clipvault /out/clipvault

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/clipvault /usr/local/bin/clipvault
ENV CLIPVAULT_RECORDINGS_DIR=/recordings CLIPVAULT_DATA_DIR=/data
VOLUME ["/data"]
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/clipvault"]
