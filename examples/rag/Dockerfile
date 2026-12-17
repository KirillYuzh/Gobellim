FROM node:22-bookworm-slim AS frontend
WORKDIR /src/examples/rag/frontend
COPY examples/rag/frontend/package.json examples/rag/frontend/package-lock.json ./
RUN npm ci
COPY examples/rag/frontend/ ./
RUN npm run build

FROM debian:bookworm-slim AS assets
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/*
COPY examples/rag/scripts /scripts
RUN sh /scripts/prepare-docs.sh /assets/data/rust-reference && sh /scripts/prepare-model.sh /assets/models/e5

FROM golang:1.24-bookworm AS builder
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl gcc libc6-dev && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY . .
RUN sh examples/rag/scripts/prepare-ort.sh /src/examples/rag/third_party/onnxruntime
WORKDIR /src/examples/rag
RUN CGO_ENABLED=1 go build -o /out/rag .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libstdc++6 && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=builder /out/rag /app/rag
COPY --from=builder /src/examples/rag/third_party/onnxruntime/lib /app/lib
COPY --from=frontend /src/examples/rag/frontend/dist /app/frontend
COPY --from=assets /assets/data /app/data
COPY --from=assets /assets/models /app/models
ENV LD_LIBRARY_PATH=/app/lib
ENV RAG_DOCS_DIR=/app/data/rust-reference/src
ENV RAG_E5_DIR=/app/models/e5
EXPOSE 8788
ENTRYPOINT ["/app/rag"]
CMD ["-addr", "0.0.0.0:8788", "-web", "/app/frontend"]
