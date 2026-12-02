# Handy shortcuts. On Windows run these from Git Bash / WSL, or just copy the
# commands into a terminal.

.PHONY: test race cover bench fuzz run

test:            ## run every test
	go test ./...

race:            ## tests with the race detector (what CI runs)
	go test -race -count=1 ./...

cover:           ## coverage per package, plus an HTML report
	go test -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1
	go tool cover -html=coverage.out -o coverage.html

bench:           ## micro-benchmarks (no network)
	go test -run='^$$' -bench=. -benchmem ./internal/...

fuzz:            ## fuzz the parsers for 30 seconds each
	go test -run='^$$' -fuzz=FuzzReadValue -fuzztime=30s ./internal/resp
	go test -run='^$$' -fuzz=FuzzMatch -fuzztime=30s ./internal/store

run:
	go run . -addr :6379 -aof appendonly.aof
