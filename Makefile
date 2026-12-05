.DEFAULT_GOAL := check

GO       ?= go
GOLANGCI_LINT ?= golangci-lint
GREMLINS ?= gremlins
FUZZTIME ?= 30s
# MUTATE_WORKERS is how many mutants Gremlins tests at once. Each runs the
# whole suite on every core, so 1 keeps a laptop cool; CI uses 4.
MUTATE_WORKERS ?= 1
# FUZZ narrows `make fuzz` to one target, e.g. `make fuzz FUZZ=FuzzScanLog`.
FUZZ     ?= Fuzz.*

.PHONY: build test lint cover fuzz mutate bench run smoke check

build:
	$(GO) build ./...
	$(GO) build -o bin/tinycask ./cmd/tinycask

test:
	$(GO) test -race -count=1 ./...

lint:
	$(GOLANGCI_LINT) run ./...

cover:
	$(GO) test -race -coverprofile=coverage.out ./...
	$(GO) tool cover -func=coverage.out

# Runs every fuzz target that exists, in every package, for FUZZTIME each
# (DD 3.4, ARCHITECTURE §13). Inputs that fail are written to the package's
# testdata/fuzz/<Target>/ and replayed by `make test`; commit them.
fuzz:
	@set -e; for pkg in $$($(GO) list ./...); do \
		list=$$($(GO) test -list '^$(FUZZ)$$' $$pkg) || exit 1; \
		for name in $$(printf '%s\n' "$$list" | grep '^Fuzz' || true); do \
			echo "fuzz $$name in $$pkg for $(FUZZTIME)"; \
			$(GO) test -run '^$$' -fuzz "^$$name$$" -fuzztime $(FUZZTIME) $$pkg; \
		done; \
	done

# Mutation testing with Gremlins v0.6.0 (ARCHITECTURE §13, DD 3.5). Install:
#   go install github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0
# Do not add --test-cpu (it breaks every test run); keep the high timeout
# coefficient (the first coverage run is cached and too fast to time from).
# Results and survivor classification: MUTATION.md.
mutate:
	$(GREMLINS) unleash -i --workers $(MUTATE_WORKERS) --timeout-coefficient 40 -E 'internal/vfs/' -E 'cmd/' .

bench:
	$(GO) test -run '^$$' -bench . -benchmem ./internal/engine/

run:
	$(GO) run ./cmd/tinycask -dir ./data

# End-to-end check of bin/tinycask with redis-cli and redis-benchmark
# (ARCHITECTURE §9, §12). Needs both tools; SMOKE_PORT picks the port.
smoke:
	./scripts/smoke.sh

check: build
	$(GO) vet ./...
	$(MAKE) lint
	$(MAKE) test
