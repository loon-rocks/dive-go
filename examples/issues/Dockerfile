FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /issues ./examples/issues/cmd/issues

FROM gcr.io/distroless/static-debian12
COPY --from=build /issues /usr/local/bin/issues
ENTRYPOINT ["issues"]
CMD ["serve", "-listen", "0.0.0.0:8080"]
