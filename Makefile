.PHONY: manual pages-build build firecracker bench mutation-audit

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

manual:
	go run ./cmd/srv-manual docs manual.html

pages-build:
	mkdir -p dist
	go run ./cmd/srv-manual docs dist/index.html
	touch dist/.nojekyll

build:
	go build -ldflags "-X srv/internal/version.Version=$(VERSION)" ./cmd/srv

firecracker:
	bash contrib/firecracker/build.sh

bench:
	go test -run '^$$' -bench . ./internal/store ./internal/service

mutation-audit:
	python3 test/mutation_audit.py
