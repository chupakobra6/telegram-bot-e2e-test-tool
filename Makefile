CLI := go run ./cmd/tg-e2e-tool
SCENARIO ?= examples/shelfy-smoke.jsonl
RATE_SWEEP_ARGS :=
RUN_BLOCK_ARGS :=
TEXT_MATRIX_ARGS :=
ifneq ($(strip $(CHAT)),)
RATE_SWEEP_ARGS += --chat $(CHAT)
endif
ifneq ($(strip $(RUNS)),)
RATE_SWEEP_ARGS += --runs $(RUNS)
endif
ifneq ($(strip $(ARTIFACT_ROOT)),)
RATE_SWEEP_ARGS += --artifact-root $(ARTIFACT_ROOT)
endif
ifneq ($(strip $(MIN_ACTION_MS)),)
RATE_SWEEP_ARGS += --min-action-ms $(MIN_ACTION_MS)
endif
ifneq ($(strip $(MAX_ACTION_MS)),)
RATE_SWEEP_ARGS += --max-action-ms $(MAX_ACTION_MS)
endif
ifneq ($(strip $(RESOLUTION_MS)),)
RATE_SWEEP_ARGS += --resolution-ms $(RESOLUTION_MS)
endif
ifneq ($(strip $(PREPARE_SCENARIO)),)
RATE_SWEEP_ARGS += $(foreach p,$(PREPARE_SCENARIO),--prepare-scenario $(p))
endif

.DEFAULT_GOAL := help

.PHONY: help setup fmt check test fixtures login chats interactive run-scenario run-block run-suite run-text-matrix rate-sweep print-config doctor clean

help:
	@printf "Available commands:\\n"
	@printf "  make setup          # go mod tidy\\n"
	@printf "  make check          # local package tests and go vet; no Telegram login\\n"
	@printf "  make test           # go test ./...\\n"
	@printf "  make doctor         # check Telegram authorization; fails when unconfirmed\\n"
	@printf "  make print-config   # show a compact config summary offline\\n"
	@printf "  make login          # create an MTProto session\\n"
	@printf "  make chats          # list visible chats/groups and optional forum topics/admins (CHAT_FILTER=..., CHAT_TOPICS=1)\\n"
	@printf "  make interactive    # JSONL interactive mode\\n"
	@printf "  make run-scenario   # run one or more JSONL scenarios (SCENARIO=..., CHAT=...)\\n"
	@printf "  make run-block      # run a block with control-target verification before reset or cleanup (SCENARIO=..., CHAT=..., CONTROL_URL=..., RUN_BLOCK_ARGS=...)\\n"
	@printf "  make run-text-matrix # run a text-case matrix from CASES=... (CHAT=...)\\n"
	@printf "  make fixtures       # generate local media fixtures under the session lock\\n"
	@printf "  make run-suite      # prepare missing fixtures and run the full Shelfy suite under one lock (CHAT=...)\\n"
	@printf "  make rate-sweep     # binary-search safe action spacing (CHAT=..., PREPARE_SCENARIO=...)\\n"
	@printf "  make clean          # remove generated artifacts under the session lock; preserve session and lock\\n"

setup:
	go mod tidy

fmt:
	gofmt -w ./cmd ./internal

check: test
	go vet ./...

test:
	go test ./...

fixtures:
	$(CLI) fixtures

login:
	$(CLI) login

chats:
	$(CLI) chats $(if $(strip $(CHAT_GROUPS)),--groups,) $(if $(strip $(CHAT_FILTER)),--filter "$(CHAT_FILTER)",) $(if $(strip $(CHAT_TOPICS)),--topics,) $(if $(strip $(CHAT_ADMINS)),--admins,) $(if $(strip $(CHAT_JSON)),--json,)

doctor:
	$(CLI) doctor

interactive:
	$(CLI) interactive

run-scenario:
	CHAT="$(CHAT)" $(CLI) run-scenario $(SCENARIO)

run-block:
	$(CLI) run-block $(RUN_BLOCK_ARGS) $(SCENARIO)

run-text-matrix:
	CHAT="$(CHAT)" $(CLI) run-text-matrix --cases "$(CASES)" $(if $(strip $(CANCEL_BUTTON_TEXT)),--cancel-button "$(CANCEL_BUTTON_TEXT)",) --wait-timeout-ms "$(or $(WAIT_TIMEOUT_MS),12000)" $(TEXT_MATRIX_ARGS)

run-suite:
	CHAT="$(CHAT)" $(CLI) run-suite

rate-sweep:
	$(CLI) rate-sweep $(RATE_SWEEP_ARGS)

print-config:
	$(CLI) print-config

clean:
	$(CLI) clean
