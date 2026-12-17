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
# GigaChat OAuth/API uses the Russian Trusted Root CA, absent from Debian.
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl \
    && curl -fsSL https://gu-st.ru/content/lending/russian_trusted_root_ca_pem.crt -o /usr/local/share/ca-certificates/russian_trusted_root_ca.crt \
    && curl -fsSL https://gu-st.ru/content/lending/russian_trusted_sub_ca_pem.crt -o /usr/local/share/ca-certificates/russian_trusted_sub_ca.crt \
    && update-ca-certificates \
    && apt-get purge -y --auto-remove curl \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=builder /out/web /app/web
COPY --from=frontend /src/examples/web/frontend/dist /app/frontend
EXPOSE 8787
ENTRYPOINT ["/app/web"]
CMD ["-addr", "0.0.0.0:8787", "-web", "/app/frontend"]
