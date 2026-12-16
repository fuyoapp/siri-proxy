BINARY := bin/siri-proxy

.PHONY: run build build-linux test vet clean docker-up docker-down

run:
	go run ./cmd/server

build:
	go build -trimpath -ldflags="-s -w" -o $(BINARY) ./cmd/server

build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o $(BINARY)-linux-amd64 ./cmd/server

test:
	go test -count=1 -race -v ./...

vet:
	go vet ./...

clean:
	rm -rf bin

docker-up:
	docker compose up -d --build

docker-down:
	docker compose down
