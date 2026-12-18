# ---- web console ----
FROM node:26-alpine AS web
WORKDIR /web
COPY web/package*.json ./
RUN npm ci --no-fund --no-audit
COPY web/ ./
RUN npm run build

# ---- backend ----
FROM golang:1.27-alpine AS go
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /internal/console/dist ./internal/console/dist
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/pacwai ./cmd/pacwai

# ---- runtime ----
FROM gcr.io/distroless/static-debian12
COPY --from=go /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=go /out/pacwai /pacwai
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/pacwai"]
