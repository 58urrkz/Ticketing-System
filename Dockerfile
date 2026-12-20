FROM golang:1.25-alpine AS builder
WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY internal internal
COPY web web
RUN CGO_ENABLED=0 go build -trimpath -o /out/seatnote .

FROM alpine:3.23
RUN apk add --no-cache ca-certificates
COPY --from=builder /out/seatnote /usr/local/bin/seatnote
USER 65532:65532
EXPOSE 8082
HEALTHCHECK --interval=6s CMD ["seatnote","--healthcheck","http://127.0.0.1:8082/actuator/health"]
ENTRYPOINT ["seatnote"]
