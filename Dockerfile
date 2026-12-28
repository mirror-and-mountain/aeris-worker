FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -o /out/aeris ./cmd/aeris

FROM docker:29-cli
RUN apk add --no-cache ca-certificates
COPY --from=build /out/aeris /usr/local/bin/aeris
COPY deploy/shared /opt/aeris/templates/shared
COPY deploy/apps /opt/aeris/templates/apps
ENV AERIS_CONTAINER_ENGINE=docker \
    AERIS_TEMPLATES_DIR=/opt/aeris/templates
ENTRYPOINT ["aeris"]
CMD ["help"]
