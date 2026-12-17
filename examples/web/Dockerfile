FROM node:22-bookworm-slim AS frontend
WORKDIR /src/examples/web/frontend
COPY examples/web/frontend/package.json examples/web/frontend/package-lock.json ./
RUN npm ci
COPY examples/web/frontend/ ./
RUN npm run build

FROM golang:1.24-bookworm AS builder
WORKDIR /src
COPY . .
WORKDIR /src/examples/web
RUN CGO_ENABLED=0 go build -o /out/web .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=builder /out/web /app/web
COPY --from=frontend /src/examples/web/frontend/dist /app/frontend
EXPOSE 8787
ENTRYPOINT ["/app/web"]
CMD ["-addr", "0.0.0.0:8787", "-web", "/app/frontend"]
