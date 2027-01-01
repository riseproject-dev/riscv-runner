# SPDX-License-Identifier: MIT
FROM golang:1.27-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

FROM build AS ghfe-build
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ghfe ./cmd/ghfe

FROM build AS scheduler-build
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/scheduler ./cmd/scheduler

FROM build AS mcp-build
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mcp ./cmd/mcp

FROM build AS dashboard-build
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/dashboard ./cmd/dashboard

FROM build AS jumpbox-build
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/jumpbox ./cmd/jumpbox

FROM build AS wsbridge-build
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/wsbridge ./cmd/wsbridge

FROM gcr.io/distroless/base-debian13 AS base
WORKDIR /app

FROM base AS ghfe
COPY --from=ghfe-build /out/ghfe /app/ghfe
ENTRYPOINT ["/app/ghfe"]

FROM base AS scheduler
COPY --from=scheduler-build /out/scheduler /app/scheduler
ENTRYPOINT ["/app/scheduler"]

FROM base AS mcp
COPY --from=mcp-build /out/mcp /app/mcp
ENTRYPOINT ["/app/mcp"]

FROM base AS dashboard
COPY --from=dashboard-build /out/dashboard /app/dashboard
ENTRYPOINT ["/app/dashboard"]

FROM base AS jumpbox
COPY --from=jumpbox-build /out/jumpbox /app/jumpbox
ENTRYPOINT ["/app/jumpbox"]

FROM base AS wsbridge
COPY --from=wsbridge-build /out/wsbridge /app/wsbridge
ENTRYPOINT ["/app/wsbridge"]
