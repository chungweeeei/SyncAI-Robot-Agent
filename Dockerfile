FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod ./
COPY cmd cmd
COPY internal internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /agent ./cmd

FROM alpine:3
RUN apk add --no-cache tzdata \
    && adduser -D -u 1000 agent \
    && install -d -o agent -g agent /app/memory
WORKDIR /app
COPY --from=build /agent /usr/local/bin/agent
COPY config config
USER agent
CMD ["agent", "-config", "config/dog.json"]
