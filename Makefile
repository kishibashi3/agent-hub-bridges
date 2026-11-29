# agent-hub-bridges root Makefile
#
# 3 つの bridge (claude2 / codex2 / tmux) をまとめて操作する統合 Makefile。
# 個別の bridge は各ディレクトリの Makefile で操作する。

BRIDGES := bridge-claude2 bridge-codex2 bridge-tmux

.PHONY: help build vet test clean deploy

help:
	@echo "agent-hub-bridges Makefile"
	@echo ""
	@echo "Targets:"
	@echo "  help     - このヘルプを表示"
	@echo "  build    - 3 つの bridge すべてを build (作業ツリーで)"
	@echo "  vet      - 3 つの bridge すべてで go vet"
	@echo "  test     - 3 つの bridge すべてで go test"
	@echo "  clean    - 3 つの bridge すべてで clean"
	@echo "  deploy   - fleet 用: main を別 clone で build して ~/.agent-hub/bin に 3 bridge の実体を配置"
	@echo ""
	@echo "deploy の使い方 (issue #285 / #348 / #349):"
	@echo "  make deploy                              - 実体を配置 (symlink は変えない)"
	@echo "  make deploy REVISION=<commit>            - origin/main がその commit のときだけ配置"
	@echo "  make deploy ACTIVATE=1 REVISION=<commit> - 実体を配置 + symlink を張り替え (REVISION 必須)"
	@echo ""
	@echo "ACTIVATE=1 のときは --activate が scripts/deploy-fleet-binary.sh に渡される。"
	@echo "ACTIVATE が未設定・空・0・false なら張り替えない。"
	@echo ""
	@echo "詳細は scripts/deploy-fleet-binary.sh の冒頭コメントと各 bridge の Makefile を参照。"

build:
	@for bridge in $(BRIDGES); do \
		echo "==> Building $$bridge"; \
		$(MAKE) -C $$bridge build || exit 1; \
	done

vet:
	@for bridge in $(BRIDGES); do \
		echo "==> Running go vet in $$bridge"; \
		$(MAKE) -C $$bridge vet || exit 1; \
	done

test:
	@for bridge in $(BRIDGES); do \
		echo "==> Running tests in $$bridge"; \
		$(MAKE) -C $$bridge test || exit 1; \
	done

clean:
	@for bridge in $(BRIDGES); do \
		echo "==> Cleaning $$bridge"; \
		$(MAKE) -C $$bridge clean || exit 1; \
	done

# deploy は各 bridge の Makefile を呼ばず、scripts/deploy-fleet-binary.sh を直接呼ぶ。
# 3 つの bridge を 1 回の script 実行で処理するため (原子性とロック)。
# ACTIVATE / REVISION は環境変数で渡しても、直接引数で渡しても良い。
# ここでは各 bridge の Makefile と同じ形 (ACTIVATE / REVISION の検証) を踏襲する。
HEX_DIGITS := 0 1 2 3 4 5 6 7 8 9 a b c d e f
hex_strip = $(if $(2),$(call hex_strip,$(subst $(firstword $(2)),,$(1)),$(wordlist 2,16,$(2))),$(1))
hex_split = $(if $(2),$(call hex_split,$(subst $(firstword $(2)),$(firstword $(2)) ,$(1)),$(wordlist 2,16,$(2))),$(1))
REVISION_VALUE = $(strip $(REVISION))
REVISION_DIGITS = $(call hex_split,$(REVISION_VALUE),$(HEX_DIGITS))
REVISION_INVALID = $(word 2,$(REVISION_VALUE))$(call hex_strip,$(REVISION_VALUE),$(HEX_DIGITS))$(if $(word 7,$(REVISION_DIGITS)),,short)$(word 41,$(REVISION_DIGITS))
deploy:
	$(if $(word 2,$(ACTIVATE))$(filter-out x1 x0 xfalse x,x$(strip $(ACTIVATE))),$(error ACTIVATE=$(ACTIVATE) は使えません。張り替えるときは ACTIVATE=1、張り替えないときは未設定か ACTIVATE=0 にしてください))
	$(if $(REVISION_VALUE),$(if $(REVISION_INVALID),$(error REVISION=$(REVISION) は使えません。7〜40 桁の 16 進 (小文字) の commit を 1 つだけ指定してください)))
	./scripts/deploy-fleet-binary.sh $(if $(filter x1,x$(strip $(ACTIVATE))),--activate) $(if $(REVISION_VALUE),--revision '$(REVISION_VALUE)')
