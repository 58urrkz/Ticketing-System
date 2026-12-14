# Compile the Go backend and embed the original SeatLock pages.
ARG GO_BUILD_IMAGE=golang:1.25-alpine
FROM ${GO_BUILD_IMAGE} AS build
WORKDIR /src
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY internal ./internal
COPY src/main/resources/static ./src/main/resources/static
RUN CGO_ENABLED=0 go build -trimpath -o /seatlock .

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /seatlock /seatlock
USER 65532:65532
EXPOSE 8082
HEALTHCHECK --interval=5s --timeout=3s --start-period=15s CMD ["/seatlock", "--healthcheck", "http://127.0.0.1:8082/actuator/health"]
ENTRYPOINT ["/seatlock"]
