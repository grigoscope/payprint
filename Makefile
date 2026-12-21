.PHONY: build test integration demo riskcheck lint run docker clean demo-docker

build:
	go build -o bin/payprint ./cmd/payprint

test:
	go test -race ./...

# Full cycle on Stellar testnet (network access, ~3-5 min).
integration:
	go test -tags=integration -count=1 -timeout 25m -v ./integration

# One-command demo without a browser; prints testnet tx hashes.
demo:
	go run ./cmd/demo

# Stage-0 feasibility check of the channel contract from Go.
riskcheck:
	go run ./cmd/riskcheck

lint:
	gofmt -l . | (! grep .)
	go vet ./...
	go vet -tags=integration ./...

run: build
	./bin/payprint

docker:
	docker compose up --build

clean:
	rm -rf bin data

demo-docker:
	docker compose run --rm --entrypoint demo payprint
