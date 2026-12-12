GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

IMAGE          ?= ghcr.io/oni-giri/browser-pier
CHROMIUM_IMAGE ?= ghcr.io/oni-giri/browser-pier-chromium

# The files tagged for Docker tests, their packages, and the tests they declare.
DOCKER_TEST_FILES = $(shell grep -rlE --include='*_test.go' '^//go:build .*docker' .)
DOCKER_TEST_PKGS  = $(sort $(dir $(DOCKER_TEST_FILES)))
# (\050 is an opening parenthesis, which make would count as its own.)
DOCKER_TEST_ALL   = $(sort $(shell LC_ALL=C awk -F'[ \050]' '/^func (Test|Fuzz|Example)/ {print $$2}' $(DOCKER_TEST_FILES) /dev/null))
# Group DOCKER_TEST_GROUP (from 0) of DOCKER_TEST_GROUPS: the tests are dealt
# out in turn by name, so each is in exactly one group. By default, all of them.
DOCKER_TEST_GROUP  ?= 0
DOCKER_TEST_GROUPS ?= 1
DOCKER_TEST_NAMES   = $(shell printf '%s\n' $(DOCKER_TEST_ALL) | \
	awk -v g='$(DOCKER_TEST_GROUP)' -v n='$(DOCKER_TEST_GROUPS)' \
	'g ~ /^[0-9]+$$/ && n ~ /^[0-9]+$$/ && n > 0 && NF && (NR - 1) % n == g')
empty :=
space := $(empty) $(empty)

.PHONY: all build docs run test test-docker test-docker-only vet lint fmt maintainability-report release-files image image-chromium push push-chromium clean

all: lint test build

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/browserpier ./cmd/browserpier

# The docs site (site/), built and put where the next build embeds it
# (internal/docs), so the binary serves its own version's docs. Needs Node;
# without it, a build has no docs and links to browserpier.com/docs.
docs:
	cd site && npm ci --no-audit --no-fund && npm run build
	find internal/docs/site -mindepth 1 ! -name .gitkeep -delete
	cp -R site/dist/. internal/docs/site/

run: build
	./bin/browserpier

test:
	$(GO) test -race ./...

# Tests that need a Docker daemon are tagged `//go:build docker`. They run
# against the browser image, so build it first. Only those tests run;
# `make test` covers the others, in the same packages too.
test-docker: image-chromium
	BROWSERPIER_TEST_IMAGE=$(CHROMIUM_IMAGE):$(VERSION) $(MAKE) test-docker-only

# The same against an image that's built already, named by BROWSERPIER_TEST_IMAGE.
# Run one package at a time by default so parallel browser suites under -race
# don't exhaust memory or starve Chromium on 4-core / 8 GB CI runners.
DOCKER_TEST_P       ?= 1
DOCKER_TEST_TIMEOUT ?= 45m
# DOCKER_TEST_RUN picks the tests: the group's, or a pattern of your own. A
# name shared with an untagged test runs both.
DOCKER_TEST_RUN     ?= ^($(subst $(space),|,$(DOCKER_TEST_NAMES)))$$
test-docker-only:
	$(if $(DOCKER_TEST_NAMES),,$(error no Docker tests found for group $(DOCKER_TEST_GROUP) of $(DOCKER_TEST_GROUPS) (groups count from 0)))
	$(GO) test -race -count=1 -tags docker -p $(DOCKER_TEST_P) -timeout $(DOCKER_TEST_TIMEOUT) -v -run '$(DOCKER_TEST_RUN)' $(DOCKER_TEST_PKGS)

# The files a release of CHANGELOG.md's newest version would attach, in
# dist/, checked as a compose file when Docker Compose is here.
release-files:
	rm -rf dist
	deploy/release-files.sh $$(awk '/^## /{print $$2; exit}' CHANGELOG.md) dist
	! docker compose version >/dev/null 2>&1 || docker compose -f dist/docker-compose.yml --env-file dist/env.example config >/dev/null

vet:
	$(GO) vet ./...

lint:
	golangci-lint run ./...

fmt:
	golangci-lint fmt ./...

# Advisory maintainability report (non-blocking; always exits 0).
# Pass BASE=<git-ref> for changed-code deltas and MAINTAINABILITY_FLAGS="-cover"
# to include changed-package test coverage.
BASE                  ?=
MAINTAINABILITY_FLAGS ?=
maintainability-report:
	@$(GO) run ./tools/maintainability $(if $(BASE),-base '$(BASE)',) $(MAINTAINABILITY_FLAGS) || true

image:
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE):$(VERSION) .

image-chromium:
	docker build -f images/chromium/Dockerfile -t $(CHROMIUM_IMAGE):$(VERSION) .

push: image
	docker push $(IMAGE):$(VERSION)

push-chromium: image-chromium
	docker push $(CHROMIUM_IMAGE):$(VERSION)

clean:
	rm -rf bin/ dist/
