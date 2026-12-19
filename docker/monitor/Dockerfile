FROM golang:1.27.5-trixie AS build
WORKDIR /src
COPY cmd/monitor/main.go .
RUN CGO_ENABLED=0 GO111MODULE=off go build -trimpath -o /monitor main.go

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /monitor /monitor
# Match the upstream Hermes UID so the monitor can read its mode-0600 .env.
USER 10000:10000
HEALTHCHECK --interval=60s --timeout=5s CMD ["/monitor", "once"]
ENTRYPOINT ["/monitor"]
