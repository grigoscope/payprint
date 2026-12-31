.PHONY: build agent agent-windows test integration klipper demo riskcheck lint run docker clean demo-docker

build:
	go build -o bin/payprint ./cmd/payprint

# The printer agent, for this machine and as a Windows .exe. AGENT_SERVER is
# the server a fresh install connects to (the operator can change it).
AGENT_SERVER ?=
AGENT_LDFLAGS = -s -w -X github.com/grigoscope/payprint/internal/agent.DefaultServer=$(AGENT_SERVER)
agent:
	go build -ldflags "$(AGENT_LDFLAGS)" -o bin/payprint-agent ./cmd/payprint-agent

agent-windows:
	GOOS=windows GOARCH=amd64 go build -ldflags "$(AGENT_LDFLAGS)" -o bin/payprint-agent.exe ./cmd/payprint-agent

test:
	go test -race ./...

# Full cycle on Stellar testnet (network access, ~3-5 min).
integration:
	go test -tags=integration -count=1 -timeout 25m -v ./integration

# A paid G-code job on unchanged Klipper + Moonraker with a simulated MCU
# (Docker, ~10 min: the simulated MCU is slow). Payments use the fake chain.
KLIPPER_PORT ?= 7125
klipper:
	docker build -q -t payprint-klipper integration/klipper
	docker run -d --rm --name payprint-klipper -p 127.0.0.1:$(KLIPPER_PORT):7125 --tmpfs /tmp:noexec payprint-klipper
	@for i in $$(seq 1 60); do curl -s 127.0.0.1:$(KLIPPER_PORT)/printer/info | grep -q '"state":"ready"' && break; sleep 2; done
	PAYPRINT_KLIPPER_URL=http://127.0.0.1:$(KLIPPER_PORT) go test -tags=klipper -count=1 -timeout 30m -run TestGCodeJobOnKlipper -v ./internal/service/; \
		status=$$?; \
		if [ $$status -ne 0 ]; then docker exec payprint-klipper tail -n 80 /home/printer/printer_data/logs/klippy.log; fi; \
		docker stop payprint-klipper >/dev/null; exit $$status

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
	go vet -tags=klipper ./...

run: build
	./bin/payprint

docker:
	docker compose up --build

clean:
	rm -rf bin data

demo-docker:
	docker compose run --rm --entrypoint demo payprint
