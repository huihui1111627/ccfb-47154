.PHONY: build test selftest run demo vet fmt

build:
	go build ./...

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w cmd internal

# Full deterministic acceptance scenario (fixed seed, ~500 lamps, 14 days):
# oracle reconciliation, astronomy references, plan constraints, switch
# moment audit and power equality. Exits non-zero on any inconsistency.
selftest:
	go run ./cmd/selftest

# Start the web configuration center + in-process simulated controller fleet.
# Open http://127.0.0.1:8080/
run:
	go run ./cmd/streetlight

demo: run
