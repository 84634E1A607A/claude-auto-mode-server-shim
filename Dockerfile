FROM golang:1-bookworm AS build
WORKDIR /src
COPY go.mod *.go ./
COPY policy/ policy/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /auto-mode-shim .

FROM scratch
COPY LICENSE /LICENSE
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /auto-mode-shim /auto-mode-shim
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/auto-mode-shim", "--listen", "0.0.0.0:8080"]
