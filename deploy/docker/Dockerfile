FROM golang:1.26@sha256:e38b9d87c900de416a12351135e18daa9e477a79faa60fcb108f9b8279b85f8c AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/diyorchestrator ./cmd/diyorchestrator
RUN scripts/build-integrations.sh /out/integrations "$TARGETOS" "$TARGETARCH"

FROM gcr.io/distroless/static-debian12:nonroot@sha256:52dcfbabb7457ea47c82f6e13af8c8a4a1d9f7b0145142b3ecab20f2b888411d
COPY --from=build /out/diyorchestrator /usr/local/bin/diyorchestrator
COPY --from=build /out/integrations /etc/diy-orchestrator/integrations
EXPOSE 8095
ENTRYPOINT ["/usr/local/bin/diyorchestrator"]
