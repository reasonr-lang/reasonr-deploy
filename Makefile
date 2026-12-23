GO ?= go

.PHONY: all check fmt-check vet lint test ansible-check

all: check

check: fmt-check vet lint test ansible-check

fmt-check:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vet:
	$(GO) vet ./...

lint:
	staticcheck ./...

test:
	$(GO) test -count=1 ./...

# The collection's playbooks parse, and every role's templates render on
# the test platform's variables.
ansible-check:
	@if command -v ansible-playbook >/dev/null; then \
	  $(GO) run ./cmd/reasonr-deploy render -C internal/check/testdata/platform -o .deploy/test staging >/dev/null && \
	  ANSIBLE_COLLECTIONS_PATH=$(CURDIR)/ansible ansible-playbook --syntax-check -i .deploy/test/inventory.yml .deploy/test/site.yml < /dev/null; \
	else echo "ansible-check: no ansible-playbook, skipped"; fi

# The stages of continuous delivery (reasonr-release): commit — the fast
# checks, no service, run before every commit by .githooks/pre-commit
# (git config core.hooksPath .githooks) and first in a release, every
# repository at once; acceptance — the slower checks, against the
# services (REASONR_TEST_*), after it.
.PHONY: commit acceptance
commit: check
acceptance:
