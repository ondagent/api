# Node rollback image for the Onda API (the image Azure Container Apps ran before the Go switch).
# The web client lives in https://github.com/ondagent/web and is built here from a pinned ref
# (git ADD needs BuildKit, the default in current Docker).
ARG WEB_REPO=https://github.com/ondagent/web.git
ARG WEB_REF=v0.13.1

FROM node:24-bookworm-slim AS web
RUN corepack enable && corepack prepare pnpm@12.11.2 --activate
ARG WEB_REPO
ARG WEB_REF
ADD ${WEB_REPO}#${WEB_REF} /web
WORKDIR /web
RUN pnpm install --frozen-lockfile --ignore-scripts
ARG VITE_API_URL=""
ENV VITE_API_URL=$VITE_API_URL
RUN pnpm build

FROM node:24-bookworm-slim AS build
RUN corepack enable && corepack prepare pnpm@12.11.2 --activate
WORKDIR /app
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
COPY apps/api/package.json apps/api/package.json
RUN pnpm install --frozen-lockfile --allow-build=argon2 --allow-build=bufferutil --allow-build=utf-8-validate --allow-build=esbuild
COPY tsconfig.base.json ./
COPY apps/api apps/api
COPY agent agent
RUN pnpm --filter api build

FROM node:24-bookworm-slim AS runtime
RUN corepack enable && corepack prepare pnpm@12.11.2 --activate
WORKDIR /app
ENV NODE_ENV=production
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
COPY apps/api/package.json apps/api/package.json
RUN pnpm install --frozen-lockfile --prod --filter api... --allow-build=argon2 --allow-build=bufferutil --allow-build=utf-8-validate --allow-build=esbuild
COPY --from=build /app/apps/api/dist apps/api/dist
COPY --from=web /web/dist apps/web/dist
COPY --from=build /app/agent agent
RUN mkdir -p /data
EXPOSE 8080
ENV PORT=8080 SERVE_WEB=true WEB_DIST=/app/apps/web/dist DATABASE_PATH=/data/app.sqlite
CMD ["node", "apps/api/dist/index.js"]
