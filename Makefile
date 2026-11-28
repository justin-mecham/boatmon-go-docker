.PHONY: build run test vet fmt tidy docker-up docker-down clean

APP := boatmon
PORT ?= 8082

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(APP) .

run:
	PORT=$(PORT) CGO_ENABLED=0 go run .

test:
	CGO_ENABLED=0 go test -v ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

tidy:
	go mod tidy

docker-up:
	docker compose up -d --build

docker-down:
	docker compose down

clean:
	rm -f $(APP) $(APP).exe
