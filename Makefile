# Where `make install` puts peep, e.g. make install BINDIR=/usr/local/bin
BINDIR ?= $(HOME)/.local/bin

.PHONY: build install

build:
	go build -o peep .

install: build
	install -d "$(DESTDIR)$(BINDIR)"
	install -m 755 peep "$(DESTDIR)$(BINDIR)/peep"
