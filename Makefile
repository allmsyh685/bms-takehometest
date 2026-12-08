.PHONY: run-mock run-adapter build vet test test-race test-scenarios demo-payment-concurrency demo-callback-concurrency clean

run-mock:
	go run ./cmd/mock-principal

run-adapter:
	go run ./cmd/adapter

build:
	go build ./...

vet:
	go vet ./...

test:
	go test -v ./...

test-race:
	go test -race -count=3 ./...

test-scenarios:
	go test -race -v ./tests/...

demo-payment-concurrency:
	go test -race -v -run 'TestScenario1_IdempotencyKey_DuplicateAndConflict|TestScenario2_SameBill_DifferentKeys_Concurrent' ./tests/...

demo-callback-concurrency:
	go test -race -v -run 'TestScenario4_ConcurrentCallbacks_SameFinalStatus' ./tests/...

clean:
	rm -f adapter.db adapter.db-wal adapter.db-shm

