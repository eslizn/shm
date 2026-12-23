export CGO_ENABLED=1
export GO111MODULE=on

.PHONY: test bench vet

test:
	go test -v -race -count=1 ./...

bench:
	go test -bench=. -benchmem -run=^$$ ./...

vet:
	@for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64 freebsd/amd64; do \
		os=$${target%/*}; arch=$${target#*/}; \
		echo "=== vet/build $$target ==="; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go vet ./... || exit 1; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build ./... || exit 1; \
	done
