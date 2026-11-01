FROM golang:1.26-alpine AS go-builder
WORKDIR /build
COPY ./docker-proxy-client/ .
RUN go mod init aicontainer-dp && \
    CGO_ENABLED=0 sh test/run.sh && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /dp ./src

# エントリーポイントも静的リンクしたバイナリを使う。
COPY ./entrypoint.go /build/entrypoint.go
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /entrypoint ./entrypoint.go

FROM yumayo-ai-base

RUN curl -fsSL https://claude.ai/install.sh | bash
RUN echo 'export PATH="$HOME/.local/bin:$PATH"' >> $HOME/.bashrc

# Install OpenAI Codex CLI
RUN bash -c "source $HOME/.nvm/nvm.sh && npm install -g @openai/codex"

# Add Node.js PATH to .bashrc
RUN echo 'export PATH="$HOME/.nvm/versions/node/$(node --version)/bin:$PATH"' >> /home/ubuntu/.bashrc

# dpで明示的にDocker Socket Proxy経由のコマンド実行を行う。
COPY --from=go-builder /dp /usr/local/bin/dp
COPY --from=go-builder /entrypoint /usr/local/lib/aicontainer/entrypoint

# 共通指示を各CLIのシステム／開発者指示として渡す。セッションの設定は書き換えない。
COPY ./system-prompt.md /tmp/aicontainer-system-prompt.md
USER root
# COPYによる親ディレクトリの暗黙作成に頼らず、ubuntuが通過・読み取りできる権限で配置する。
RUN install -d -m 0755 /etc/aicontainer && \
    install -m 0644 /tmp/aicontainer-system-prompt.md /etc/aicontainer/system-prompt.md && \
    rm /tmp/aicontainer-system-prompt.md && \
    mkdir -p /usr/local/lib/aicontainer/bin /opt/aicontainer/bin && \
    ln -s /home/ubuntu/.local/bin/claude /usr/local/lib/aicontainer/bin/claude && \
    bash -c 'export NVM_DIR=/home/ubuntu/.nvm; source "$NVM_DIR/nvm.sh" && \
      ln -s "$(command -v codex)" /usr/local/lib/aicontainer/bin/codex && \
      ln -s "$(command -v node)" /usr/local/bin/node' && \
    ln -s /usr/local/lib/aicontainer/entrypoint /opt/aicontainer/bin/claude && \
    ln -s /usr/local/lib/aicontainer/entrypoint /opt/aicontainer/bin/codex
USER ubuntu
# rootでは見逃すアクセス権の問題を、CLIと同じユーザーでビルド時に検出する。
RUN test -f /etc/aicontainer/system-prompt.md && cat /etc/aicontainer/system-prompt.md > /dev/null
ENV PATH="/opt/aicontainer/bin:${PATH}"
# nvmや~/.local/binのPATH設定後も、対話Bashでは必ずラッパーを選ぶ。
RUN echo 'export PATH="/opt/aicontainer/bin:$PATH"' >> /home/ubuntu/.bashrc

# ファイアウォール設定だけを昇格し、CLI や任意コマンドの root 実行は許可しない。
USER root
RUN echo "ubuntu ALL=(root) NOPASSWD: /usr/local/lib/aicontainer/entrypoint --init-firewall claude, /usr/local/lib/aicontainer/entrypoint --init-firewall codex" > /etc/sudoers.d/ubuntu-firewall && \
  chmod 0440 /etc/sudoers.d/ubuntu-firewall
USER ubuntu

# ボリュームマウントポイント（セッション共有用）
RUN mkdir -p /home/ubuntu/.ai-session

WORKDIR /workspace

ENTRYPOINT ["/usr/local/lib/aicontainer/entrypoint"]
CMD ["bash"]
