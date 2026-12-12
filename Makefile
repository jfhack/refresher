GO      ?= go
VERSION ?= $(shell tr -d '[:space:]' <version 2>/dev/null)
ifeq ($(strip $(VERSION)),)
$(error no version: put it in ./version or pass VERSION=)
endif
LDFLAGS := -s -w -X main.version=$(VERSION)
DIST    ?= dist
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct 2>/dev/null || date +%s)

# <asset arch>:<GOARCH>:<GOARM>; asset arch names must match install.sh.
PLATFORMS := amd64:amd64: arm64:arm64: armv7:arm:7 armv6:arm:6

SHELL_SCRIPTS := install.sh packaging/test/systemd-install-test.sh

.PHONY: all build vet test lint integration dist clean
all: lint test build

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o refresher ./cmd/refresher

vet:
	$(GO) vet ./...
	$(GO) vet -tags integration ./internal/integration/

test: vet
	$(GO) test ./...

lint: vet
	@unformatted=$$(gofmt -l cmd internal); \
	if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi
	shellcheck $(SHELL_SCRIPTS)

integration:
	$(GO) test -tags integration -count=1 -timeout 15m -v ./internal/integration/

dist:
	rm -rf $(DIST)
	mkdir -p $(DIST)
	@set -e; for p in $(PLATFORMS); do \
		arch=$${p%%:*}; rest=$${p#*:}; goarch=$${rest%%:*}; goarm=$${rest#*:}; \
		name=refresher_$(VERSION)_linux_$$arch; dir=$(DIST)/$$name; \
		echo "build $$name (GOARCH=$$goarch GOARM=$$goarm)"; \
		mkdir -p $$dir/packaging/systemd; \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$goarch GOARM=$$goarm \
			$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $$dir/refresher ./cmd/refresher; \
		cp install.sh config.example.toml README.md LICENSE $$dir/; \
		cp packaging/systemd/refresher.service packaging/systemd/refresher-user.service $$dir/packaging/systemd/; \
		tar -C $(DIST) --sort=name --owner=0 --group=0 --numeric-owner --mtime=@$(SOURCE_DATE_EPOCH) \
			-cf - $$name | gzip -9n >$(DIST)/$$name.tar.gz; \
		rm -rf $$dir; \
	done
	cp install.sh $(DIST)/install.sh
	cd $(DIST) && sha256sum *.tar.gz install.sh >checksums.txt
	@cat $(DIST)/checksums.txt

clean:
	rm -rf refresher $(DIST)
