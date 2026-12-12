FROM golang:1.27.5-trixie AS build
WORKDIR /src
COPY cmd/google-token/main.go .
RUN CGO_ENABLED=0 GO111MODULE=off go build -trimpath -o /google-token main.go

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /google-token /google-token
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s CMD ["/google-token", "health"]
ENTRYPOINT ["/google-token"]
CMD ["serve", "8080"]
