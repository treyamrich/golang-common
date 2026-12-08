.PHONY: check test lint

# The full gate: what CI runs and what an agent runs before calling work done.
check:
	ci/check.sh

test:
	go test ./...

lint:
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run --disable paralleltest,tparallel ./...
