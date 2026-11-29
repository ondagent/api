# Go parity image for the Onda API (not deployed; see deploy/README.md).
# Builds the same API as apps/api with the same SQLite database contract.
FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY backend-go/go.mod backend-go/go.sum ./backend-go/
RUN cd backend-go && go mod download
COPY backend-go ./backend-go
RUN cd backend-go && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/onda-api ./cmd/onda-api && mkdir /out/data

FROM node:24-bookworm-slim AS web
WORKDIR /app
RUN corepack enable && corepack prepare pnpm@12.11.2 --activate
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
COPY apps/api/package.json apps/api/package.json
COPY apps/web/package.json apps/web/package.json
RUN pnpm install --frozen-lockfile --ignore-scripts
COPY tsconfig.base.json ./
COPY apps/web apps/web
ARG VITE_API_URL=""
ENV VITE_API_URL=$VITE_API_URL
RUN pnpm --filter web build

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/onda-api /app/onda-api
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=web /app/apps/web/dist /app/apps/web/dist
ENV PORT=8080 SERVE_WEB=true WEB_DIST=/app/apps/web/dist DATABASE_PATH=/data/app.sqlite
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/app/onda-api"]
