.PHONY: build demo test verify agent-test agents-live agents-live-rule

build:
	go build -buildvcs=false -trimpath -ldflags="-s -w" -o broker ./cmd/broker

demo: build
	python3 scripts/demo.py

agent-test: build
	python3 scripts/agent_smoke.py

agents-live: build
	python3 scripts/agents_live.py

agents-live-rule: build
	python3 scripts/agents_live.py --with-rule

test:
	go test -race -count=1 ./...

verify: build test
	go vet ./...
	go mod verify
	python3 examples/codex-hooks/test_guard.py
	python3 scripts/test_android_images.py
	python3 -B scripts/test_gradle_memory.py
	python3 -B scripts/test_memory_matrix.py
	python3 -B scripts/test_ram_acceptance.py
	python3 -B scripts/test_release.py
	python3 -B scripts/test_sign_release.py
	python3 -B scripts/test_homebrew.py
	python3 -B scripts/test_install.py
	python3 -B scripts/test_client_queue.py
	python3 scripts/demo.py --check

.PHONY: install uninstall enable disable
install: build
	python3 scripts/install.py install

uninstall enable disable:
	python3 scripts/install.py $@
