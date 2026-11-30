FROM --platform=$BUILDPLATFORM golang:1.26.11-bookworm AS build
WORKDIR /src
COPY backend-go/go.mod backend-go/go.sum ./backend-go/
RUN cd backend-go && go mod download
COPY backend-go ./backend-go
ARG TARGETOS
ARG TARGETARCH
RUN cd backend-go && GOOS=$TARGETOS GOARCH=$TARGETARCH CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/onda-api ./cmd/onda-api && mkdir /out/data

FROM gcr.io/distroless/static-debian12:nonroot AS api
WORKDIR /app
COPY --from=build /out/onda-api /app/onda-api
COPY --from=build --chown=65532:65532 /out/data /data
ENV PORT=8080 SERVE_WEB=false DATABASE_PATH=/data/app.sqlite
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/app/onda-api"]

FROM api AS with-web
COPY web-dist/ /app/apps/web/dist/
ENV SERVE_WEB=true WEB_DIST=/app/apps/web/dist
