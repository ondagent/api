# Node rollback image for the Onda API (the image Azure Container Apps ran before the Go switch).
# The web client lives in https://github.com/ondagent/web and is built here from a pinned ref
# (downloaded as a source tarball from GitHub, so any Docker builder works; ARG WEB_REF picks the tag).
FROM node:24-bookworm-slim AS web
RUN corepack enable && corepack prepare pnpm@12.11.2 --activate
ARG WEB_REPO=ondagent/web
ARG WEB_REF=v0.13.1
RUN mkdir -p /web && node -e "fetch('https://codeload.github.com/'+process.argv[1]+'/tar.gz/'+process.argv[2]).then(r=>{if(!r.ok)throw new Error('web download failed: HTTP '+r.status);return r.arrayBuffer()}).then(b=>require('fs').writeFileSync('/tmp/web.tgz',Buffer.from(b)))" "$WEB_REPO" "$WEB_REF" \
 && tar -xzf /tmp/web.tgz --strip-components=1 -C /web && rm /tmp/web.tgz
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
