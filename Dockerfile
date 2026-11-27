# Static gorai-pool binary on distroless (CA certificates included; the time
# zone database is embedded in the binary via time/tzdata).
FROM golang:1.26 AS build
WORKDIR /src
ENV GOWORK=off CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags "-s -w" -o /out/gorai-pool .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/gorai-pool /gorai-pool
COPY robot.json /etc/gorai-pool/robot.json
ENTRYPOINT ["/gorai-pool", "run", "/etc/gorai-pool/robot.json"]
