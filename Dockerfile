FROM public.ecr.aws/docker/library/golang:1.26-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /buckit .

FROM public.ecr.aws/docker/library/debian:trixie-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates postgresql-client mariadb-client openssh-client \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /buckit /usr/local/bin/buckit
USER 65532:65532
ENTRYPOINT ["buckit"]
