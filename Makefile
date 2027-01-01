BIN     := twin
BINDIR  ?= $(HOME)/bin
PREFIX  ?= /usr/local
# Build stamp shown by `twin --version`, so a running build is identifiable.
STAMP   := $(shell date +%Y-%m-%dT%H:%M)
LDFLAGS := -X github.com/rhsev/mark-twin/internal/twin.Build=$(STAMP)

.PHONY: build release notarize link unlink install uninstall test clean

build:
	go build -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/twin

release:
	GOOS=darwin GOARCH=arm64 go build -ldflags="-s -w $(LDFLAGS)" -o twin-macos-arm64 ./cmd/twin
	GOOS=darwin GOARCH=amd64 go build -ldflags="-s -w $(LDFLAGS)" -o twin-macos-amd64 ./cmd/twin
	GOOS=linux GOARCH=amd64 go build -ldflags="-s -w $(LDFLAGS)" -o twin-linux-amd64 ./cmd/twin
	GOOS=linux GOARCH=arm64 go build -ldflags="-s -w $(LDFLAGS)" -o twin-linux-arm64 ./cmd/twin

# Developer ID signature and notarization for the two macOS binaries. Builds
# the release first, so the files always match the source. The identity and the
# notarytool keychain profile belong to whoever publishes:
#   make notarize IDENTITY="Developer ID Application: ..." NOTARY_PROFILE=name
# A bare binary cannot carry a stapled ticket; macOS looks it up online.
IDENTITY       ?=
NOTARY_PROFILE ?=
SIGN_ID        := com.rhsev.twin
MACOS_BINS     := $(BIN)-macos-arm64 $(BIN)-macos-amd64

notarize: release
	@test -n "$(IDENTITY)" && test -n "$(NOTARY_PROFILE)" || \
		{ echo "set IDENTITY and NOTARY_PROFILE"; exit 1; }
	codesign --force --options runtime --timestamp \
		--identifier $(SIGN_ID) --sign "$(IDENTITY)" $(MACOS_BINS)
	codesign --verify --strict $(MACOS_BINS)
	@rm -f $(BIN)-notarize.zip
	@zip -qj $(BIN)-notarize.zip $(MACOS_BINS)
	@xcrun notarytool submit $(BIN)-notarize.zip \
		--keychain-profile "$(NOTARY_PROFILE)" --wait > $(BIN)-notarize.log 2>&1; \
		cat $(BIN)-notarize.log; rm -f $(BIN)-notarize.zip; \
		grep -q "status: Accepted" $(BIN)-notarize.log
	@rm -f $(BIN)-notarize.log

# Link once, then never again: rebuilding is deploying. Convention: ../BUILD.md.
link: build
	@install -d $(BINDIR)
	@ln -sfn $(CURDIR)/$(BIN) $(BINDIR)/$(BIN)
	@echo "linked $(BINDIR)/$(BIN) -> $(CURDIR)/$(BIN)"

unlink:
	rm -f $(BINDIR)/$(BIN)

# Published repo: `install` copies into $(PREFIX)/bin for anyone who clones
# this. A clone is not a stable place to point a symlink at.
install: build
	install -d $(PREFIX)/bin
	install -m 755 $(BIN) $(PREFIX)/bin/$(BIN)

uninstall:
	rm -f $(PREFIX)/bin/$(BIN)

test:
	go test ./...

clean:
	rm -f $(BIN) twin-macos-arm64 twin-macos-amd64 twin-linux-amd64 twin-linux-arm64
