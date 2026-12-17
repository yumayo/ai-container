# install.sh / uninstall.sh を呼び出すだけの薄いラッパーです。
# 使い方: make help

.DEFAULT_GOAL := help
.PHONY: help artifact install launcher base proxy main rebuild uninstall

help: ## このヘルプを表示する
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*## "}; {printf "  make %-10s %s\n", $$1, $$2}'

artifact: install ## make install と同じ

install: ## ランチャーとすべてのイメージをビルドする（bash install.sh と同じ）
	bash install.sh all

launcher: ## ホスト用の aicontainer コマンドだけをビルドして配置する
	bash install.sh launcher

base: ## ベースイメージ yumayo-ai-base だけをビルドする
	bash install.sh base

proxy: ## プロキシのイメージだけをビルドする
	bash install.sh proxy

main: ## メインイメージ yumayo-ai だけをビルドする
	bash install.sh main

rebuild: ## キャッシュを使わずにすべてを再ビルドする
	bash install.sh rebuild

uninstall: ## イメージ・コンテナ・ランチャーなどを削除する
	bash uninstall.sh
