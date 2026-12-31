FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /kvmctl ./cmd/kvmctl

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /kvmctl /kvmctl
EXPOSE 8080
ENTRYPOINT ["/kvmctl", "-listen", "0.0.0.0:8080"]
