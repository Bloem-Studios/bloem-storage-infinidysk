.PHONY: test vet build verify

GO ?= go

vet:
	GOWORK=off $(GO) vet ./...

test:
	GOWORK=off $(GO) test -race -count=1 ./...

build:
	GOWORK=off CGO_ENABLED=0 $(GO) build -trimpath -o bin/bloem-storage-infinidysk ./cmd/bloem-storage-infinidysk

verify: vet test build
