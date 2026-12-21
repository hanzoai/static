.PHONY: build vet test lint yaegi_test vendor clean

export GO111MODULE=on

default: build vet test

build:
	CGO_ENABLED=0 go build -ldflags="-s -w" -o static ./cmd/static

vet:
	CGO_ENABLED=0 go vet ./...

test:
	CGO_ENABLED=0 go test -v -cover ./...

lint:
	golangci-lint run

yaegi_test:
	yaegi test -v .

vendor:
	go mod vendor

clean:
	rm -rf ./static ./vendor
