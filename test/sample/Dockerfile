FROM golang:1.22-bookworm AS build
WORKDIR /src
COPY go.mod ./
COPY svc.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/svc .
FROM gcr.io/distroless/static-debian12
COPY --from=build /out/svc /svc
ENTRYPOINT ["/svc"]
