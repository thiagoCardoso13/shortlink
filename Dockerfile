FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/shortlink ./cmd/shortlink \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/bench ./cmd/bench \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/delayproxy ./cmd/delayproxy

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/shortlink /out/bench /out/delayproxy /
EXPOSE 8080
ENTRYPOINT ["/shortlink"]
