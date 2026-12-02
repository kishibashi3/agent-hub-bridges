# client-litellm (Python)。root の Makefile (Go bridge 用) とは独立。

VENV := .venv
PY := $(VENV)/bin/python

.PHONY: venv lint test run clean

venv:
	python3 -m venv $(VENV)
	$(PY) -m pip install -e ".[dev]"

lint:
	$(PY) -m ruff check src tests

test:
	$(PY) -m pytest

run:
	$(PY) -m client_litellm

clean:
	rm -rf $(VENV) .pytest_cache .ruff_cache
