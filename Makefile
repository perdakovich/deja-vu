BINARY := deja
CMD := ./cmd/deja
PREFIX ?= /usr/local

.PHONY: build test test-lowmem lint install release-dry demo

build:
	go build -o $(BINARY) $(CMD)

test:
	go test ./...

test-lowmem:
	GOGC=50 GOMEMLIMIT=1500MiB GOMAXPROCS=1 go test -p 1 -gcflags="all=-c=1" ./...

lint:
	golangci-lint run

install:
	go install $(CMD)

release-dry:
	goreleaser release --snapshot --clean

demo:
	fixtures/synthetic/make_opencode_db.sh
	DEJA_CLAUDE_ROOT=$$(pwd)/fixtures/synthetic/claude \
	DEJA_CODEX_ROOT=$$(pwd)/fixtures/synthetic/codex \
	DEJA_OPENCODE_DB=$$(pwd)/fixtures/synthetic/opencode.db \
	DEJA_INDEX_DIR=$$(mktemp -d)/deja-index.db \
	go run $(CMD) --rebuild frobnicator
