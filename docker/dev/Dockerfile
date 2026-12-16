# 開発用コンテナ。AIコンテナから dp 経由で Go・Python・Node.js のテストやビルドを実行する。
# ネットワークは compose の internal ネットワークに限定するため、必要なツールはここで導入しておく。
FROM golang:1.26-trixie

RUN apt-get update \
    && apt-get install -y --no-install-recommends python3 nodejs \
    && rm -rf /var/lib/apt/lists/*

# root ではファイル権限のテストが省略されるため、一般ユーザーで実行する。
# ソースは読み取り専用でマウントするので、ホストのユーザーと UID/GID を合わせる。
ARG UID=1000
ARG GID=1000
RUN groupadd --gid "${GID}" dev \
    && useradd --uid "${UID}" --gid "${GID}" --home-dir /build/home --no-create-home dev \
    && mkdir -p /build/home /build/go-cache /build/go \
    && chown -R dev:dev /build

# ルートファイルシステムは読み取り専用のため、書き込みはボリューム /build と tmpfs /tmp に限る。
ENV HOME=/build/home \
    GOCACHE=/build/go-cache \
    GOPATH=/build/go \
    GOTOOLCHAIN=local \
    PYTHONDONTWRITEBYTECODE=1

USER dev
