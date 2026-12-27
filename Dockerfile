# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/send . && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/send /send
COPY --from=build --chown=65532:65532 /out/data /data
ENV PORT=8087 KEPT_DATA=/data
EXPOSE 8087
VOLUME ["/data"]
USER nonroot:nonroot
ENTRYPOINT ["/send"]
