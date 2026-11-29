# Go release image for the Onda API (same SQLite contract as the Node image).
# The web client lives in https://github.com/ondagent/web and is built here from a pinned ref
# (downloaded as a source tarball from GitHub, so any Docker builder works; ARG WEB_REF picks the tag).
FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY backend-go/go.mod backend-go/go.sum ./backend-go/
RUN cd backend-go && go mod download
COPY backend-go ./backend-go
RUN cd backend-go && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/onda-api ./cmd/onda-api && mkdir /out/data

FROM node:24-bookworm-slim AS web
WORKDIR /web
RUN corepack enable && corepack prepare pnpm@12.11.2 --activate
ARG WEB_REPO=ondagent/web
ARG WEB_REF=v0.13.1
RUN mkdir -p /web && node -e "fetch('https://codeload.github.com/'+process.argv[1]+'/tar.gz/'+process.argv[2]).then(r=>{if(!r.ok)throw new Error('web download failed: HTTP '+r.status);return r.arrayBuffer()}).then(b=>require('fs').writeFileSync('/tmp/web.tgz',Buffer.from(b)))" "$WEB_REPO" "$WEB_REF" \
 && tar -xzf /tmp/web.tgz --strip-components=1 -C /web && rm /tmp/web.tgz
RUN pnpm install --frozen-lockfile --ignore-scripts
ARG VITE_API_URL=""
ENV VITE_API_URL=$VITE_API_URL
RUN pnpm build

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/onda-api /app/onda-api
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=web /web/dist /app/apps/web/dist
ENV PORT=8080 SERVE_WEB=true WEB_DIST=/app/apps/web/dist DATABASE_PATH=/data/app.sqlite
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/app/onda-api"]
