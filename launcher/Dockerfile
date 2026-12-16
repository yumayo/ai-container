# ホストで実行する aicontainer コマンドをビルドする。ホストへの Go のインストールは不要。
# bash install.sh launcher から docker build --output で実行ファイルだけを取り出す。
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 go vet ./... && \
    CGO_ENABLED=0 go test ./... && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/aicontainer .

FROM scratch
COPY --from=build /out/aicontainer /aicontainer
