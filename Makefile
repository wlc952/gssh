PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin
FISHDIR ?= $(PREFIX)/share/fish/vendor_completions.d

.PHONY: build test clean install uninstall install-fish uninstall-fish

build:
	go build -o bin/gssh ./cmd/gssh

test:
	go test -cover ./...

clean:
	$(RM) bin/gssh

install: build
	install -d "$(DESTDIR)$(BINDIR)"
	install -m 0755 bin/gssh "$(DESTDIR)$(BINDIR)/gssh"

uninstall:
	$(RM) "$(DESTDIR)$(BINDIR)/gssh"

install-fish: build
	install -d "$(DESTDIR)$(FISHDIR)"
	bin/gssh completion fish > "$(DESTDIR)$(FISHDIR)/gssh.fish"

uninstall-fish:
	$(RM) "$(DESTDIR)$(FISHDIR)/gssh.fish"
