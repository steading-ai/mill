# Build, test, and lint for mill.
#
# Tools come from mise.toml. Run `mise install` once; the shims put every tool
# used below on PATH. The only system package assumed is podman, which
# testcontainers and the development stack use.

MODULE  := github.com/steading-ai/mill
BINARY  := mill

# Version is the nearest v-prefixed tag. A build from exactly that tag on a
# clean tree is the release, `0.1.0`, and nothing else is: any other build
# carries a development marker as semver build metadata — `0.1.0+dev.3.4bd4269`,
# the commits past the tag and the commit, with `.dirty` when the tree has
# local changes — so `mill version` and a package's file name both say what
# they were built from, and rpm orders the build after the tag it grew from.
# Without a tag the build is 0.0.0 with the same marker. `make version`
# prints it.
GIT_DESCRIBE := $(shell git describe --tags --match 'v*' --long --dirty 2>/dev/null)
ifneq ($(GIT_DESCRIBE),)
VERSION ?= $(shell echo '$(GIT_DESCRIBE)' | sed -E 's/^v//; s/-0-g[0-9a-f]+$$//; s/-([0-9]+)-g([0-9a-f]+)$$/+dev.\1.\2/; s/-([0-9]+)-g([0-9a-f]+)-dirty$$/+dev.\1.\2.dirty/')
else
GIT_SHA   := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
GIT_DIRTY := $(shell git diff-index --quiet HEAD -- 2>/dev/null || echo .dirty)
VERSION   ?= 0.0.0+dev.0.$(GIT_SHA)$(GIT_DIRTY)
endif

LDFLAGS := -X $(MODULE)/internal/version.version=$(VERSION)

# What `make package` produces, where, and what node calls each operating
# system and CPU. A packager overrides PACKAGE_ARCHES to build one
# architecture and DESTDIR to say where the finished rpms go; the staging
# tree stays under dist/.
DIST           := dist
STAGE          := $(DIST)/stage
DESTDIR        ?= $(DIST)
PACKAGE_ARCHES ?= arm64 amd64
NODE_OS_linux  := linux
NODE_OS_darwin := darwin
NODE_CPU_arm64 := arm64
NODE_CPU_amd64 := x64

# The commit's time, in seconds, which every timestamp in an archive and
# an rpm takes, so one commit always builds the same bytes. Empty outside
# a git checkout.
COMMIT_EPOCH := $(shell git log -1 --format=%ct 2>/dev/null)

GINKGO := ginkgo -r -p --randomize-all --fail-on-pending --keep-going

MIGRATIONS := internal/store/migrations

COMPOSE := podman compose
# Silence podman's "executing external compose provider" banner.
export PODMAN_COMPOSE_WARNING_LOGS = false

.PHONY: all build version check test test-unit test-db test-acceptance lint lint-contract check-breaking check-generated typecheck-ts generate sidecar-deps sidecar-build package release image-tags FORCE clean db-up db-down db-reset db-migrate

all: build

# The gate before a release, and what CI runs: every lint the commit hook
# applies, the contract report it deliberately does not, and every spec.
check: lint lint-contract test

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/mill

# The version a build from this tree carries, as `mill version` prints it.
version:
	@echo $(VERSION)

# Every spec. Database specs need podman for testcontainers.
test:
	$(GINKGO) ./...

# Specs that run without external services.
test-unit:
	$(GINKGO) --label-filter='!db' ./...

# Specs that need a real PostgreSQL, labelled "db".
test-db:
	$(GINKGO) --label-filter='db' ./...

# The acceptance suite: the whole mill against real dependencies — a real
# skift, a real GitLab, the real sidecar, a real Claude account. It costs
# money and spends merge requests, so it is off in `make test` and turned on
# here alone. docs/runbook.md is what it needs, what it leaves behind, and
# how to clean up after it.
#
# The specs are independent and run in parallel, so the suite's wall clock is
# its slowest scenario rather than their sum.
test-acceptance: sidecar-build
	MILL_ACCEPTANCE=1 ginkgo -p --randomize-all --fail-on-pending --timeout=90m ./tests/acceptance

# The gate a commit passes. go vet catches what golangci-lint's analyzers do
# not overlap with; the rules that carry design decisions (depguard,
# forbidigo) live in .golangci.yml. buf lints the proto contracts for style
# and documentation, and sqlc parses the migrations and the queries against
# each other, so a query the schema cannot answer fails the build rather than
# a spec.
#
# Compatibility of the contract is deliberately not here: mill's protos move
# with its design, so a breaking change is a thing a node does on purpose and
# a commit gate that refuses it is the wrong instrument. lint-contract
# reports it instead. See proto/README.md.
lint:
	go vet ./...
	golangci-lint run ./...
	buf lint
	sqlc vet
	jactionlint
	$(MAKE) --no-print-directory check-generated
	$(MAKE) --no-print-directory typecheck-ts

# The compatibility report: what this tree's contract would break for a
# client generated from main. It is out of `lint` and so out of the
# pre-commit hook, and in `check`, which is what CI and a person run before a
# release. Run it by hand whenever a proto changes; proto/README.md says when
# breaking it is allowed.
lint-contract:
	@$(MAKE) --no-print-directory check-breaking

# The proto contracts are compared against main, so a change that would
# break a generated client is named. A checkout whose main carries no
# proto/ — before this contract first landed there, or a clone with no main
# branch — has nothing to compare against, and buf treats an empty module as
# an error rather than as "no breaking changes".
check-breaking:
	@if git cat-file -e main:proto 2>/dev/null; then \
	  buf breaking --against '.git#branch=main'; \
	 else \
	  echo "buf breaking: main carries no proto/ to compare against; skipped"; \
	 fi

# Generated code is committed, so a consumer needs no proto toolchain. Both
# templates are regenerated into a scratch tree and compared against this
# one; either lagging its proto fails the build. Specs living beside
# generated packages are hand-written and excluded from the comparison.
check-generated: sidecar-deps
	@tmp=$$(mktemp -d) && trap 'rm -rf "$$tmp"' EXIT && \
	  buf generate -o "$$tmp" && \
	  buf generate --template buf.gen.ts.yaml -o "$$tmp" && \
	  if ! diff -r --exclude='*_test.go' "$$tmp/gen" gen || \
	     ! diff -r "$$tmp/sidecar/gen" sidecar/gen; then \
	    echo "lint: generated code is stale relative to proto/; run make generate"; \
	    exit 1; \
	  fi
	@sqlc diff || { \
	  echo "lint: generated queries are stale relative to $(MIGRATIONS) or the query files; run make generate"; \
	  exit 1; \
	 }

# Code generators. Each is deterministic: running twice leaves the tree
# unchanged, which check-generated relies on.
generate: sidecar-deps
	go generate ./...
	buf generate
	buf generate --template buf.gen.ts.yaml
	sqlc generate

# The sidecar is the other end of the harness wire, so the generated
# TypeScript has to type-check for the same reason the generated Go has to
# compile.
typecheck-ts: sidecar-deps
	pnpm --dir sidecar exec tsc --noEmit

# protoc-gen-es is a node package, so the TypeScript half of the contract
# cannot be generated or checked without the sidecar's dependencies. The
# lockfile pins them and pnpm's content-addressable store makes a warm
# install offline and near-instant.
sidecar-deps:
	@pnpm install --dir sidecar --frozen-lockfile --prefer-offline --silent

# The sidecar the worker spawns per skill step, compiled to
# sidecar/dist/main.js. The specs build it themselves; this is for running it
# by hand and for whoever packages a worker.
sidecar-build: sidecar-deps
	pnpm --dir sidecar run build

# The packages: one rpm per architecture under DESTDIR, dist/ by default,
# from packaging/nfpm.yaml. A
# package is the binary, the built sidecar with its production dependencies,
# the workflows, the system unit and the default configuration, so a host
# installs it with no checkout, no Go toolchain and no pnpm (packaging/).
# The architectures share one staging tree, so they are built one after the
# other whatever -j says.
package: sidecar-build
	@for arch in $(PACKAGE_ARCHES); do $(MAKE) --no-print-directory package-$$arch || exit 1; done

# The sidecar the worker spawns, resolved for one platform, <os>_<arch> as
# goreleaser spells it: dist/sidecar/linux_amd64 and so on. The build is
# plain JavaScript, so any host resolves any platform.
#
# The Claude Agent SDK carries its command as one native package per
# platform, chosen by pnpm from what the tree says it supports. The
# lockfile records a platform's CPU and OS but not its C library, so the
# musl variant lands beside the glibc one and is removed: the packages are
# for glibc systems, and the variant is two hundred megabytes of binary
# nothing there loads. pnpm's own records of the install go too: one holds
# the time of the install and the path it ran in, so it would make two
# builds of one commit differ, and nothing at run time reads any of them.
# So does the lockfile, once it has been installed from: it names every
# platform's variant, and an SBOM read from it would list packages the
# tree does not hold.
sidecar-%: sidecar-build
	rm -rf $(DIST)/sidecar/$*
	mkdir -p $(DIST)/sidecar/$*
	cp -R sidecar/dist sidecar/package.json sidecar/pnpm-lock.yaml $(DIST)/sidecar/$*/
	printf 'nodeLinker: hoisted\nsupportedArchitectures:\n  os: [%s]\n  cpu: [%s]\n' \
	  $(NODE_OS_$(word 1,$(subst _, ,$*))) $(NODE_CPU_$(word 2,$(subst _, ,$*))) > $(DIST)/sidecar/$*/pnpm-workspace.yaml
	pnpm install --dir $(DIST)/sidecar/$* --prod --frozen-lockfile --prefer-offline --silent
	rm -rf $(DIST)/sidecar/$*/node_modules/@anthropic-ai/claude-agent-sdk-linux-*-musl
	rm -f $(DIST)/sidecar/$*/pnpm-workspace.yaml $(DIST)/sidecar/$*/pnpm-lock.yaml \
	  $(DIST)/sidecar/$*/node_modules/.modules.yaml \
	  $(DIST)/sidecar/$*/node_modules/.pnpm-workspace-state-v1.json \
	  $(DIST)/sidecar/$*/node_modules/.pnpm/lock.yaml
	rmdir $(DIST)/sidecar/$*/node_modules/.pnpm

# One architecture's staged tree, laid out as a release archive is: the
# binary cross-compiled, the sidecar resolved for linux on that CPU, the
# workflows and the rate table. Both products are pure Go and plain
# JavaScript, so this builds on any host. What packages this tree, nfpm
# below or the main-branch image (.github/workflows/publish.yml,
# packaging/Containerfile), reads it from here without rebuilding it.
stage-%: sidecar-linux_%
	rm -rf $(STAGE)
	mkdir -p $(STAGE)
	GOOS=linux GOARCH=$* CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(STAGE)/mill ./cmd/mill
	cp -R $(DIST)/sidecar/linux_$* $(STAGE)/sidecar
	cp -R workflows $(STAGE)/workflows
	cp packaging/rates.yaml $(STAGE)/rates.yaml

package-%: stage-%
	$(call rpm,$*,$(DESTDIR))

# rpm runs nfpm over packaging/nfpm.yaml for GOARCH $(1), around the tree
# in dist/stage, and writes the package into $(2). Every timestamp in it
# is the commit's.
rpm = mkdir -p $(2) && MILL_VERSION='$(VERSION)' MILL_ARCH=$(1) \
  $(if $(COMMIT_EPOCH),SOURCE_DATE_EPOCH=$(COMMIT_EPOCH)) \
  nfpm package --config packaging/nfpm.yaml --packager rpm --target $(2)/

# What a release uploads, in dist/release/: for each platform an archive
# and its SBOM, an rpm for each linux architecture, and SHA256SUMS over
# them all. goreleaser builds the archives from .goreleaser.yaml, always
# as a snapshot: it publishes nothing and takes its version from here, so
# a rehearsal and a release are the same build. Each linux archive is then
# unpacked into dist/stage in turn, as `make unpack-<arch>` does, and the
# rpm built around it, so an rpm holds the very bytes a release's archive
# does; the release image is built from the same unpacked tree.
#
# Every timestamp in an archive and an rpm is the commit's, passed in each
# spelling goreleaser's templates and nfpm take.
RELEASE_DIR       := $(DIST)/release
RELEASE_PLATFORMS := linux_amd64 linux_arm64 darwin_amd64 darwin_arm64

# sha256sum's output, from whichever of the two tools this machine has.
SHA256SUM := $(shell command -v sha256sum >/dev/null 2>&1 && echo sha256sum || echo shasum -a 256)

release: $(foreach platform,$(RELEASE_PLATFORMS),sidecar-$(platform))
	rm -rf $(RELEASE_DIR)
	test -n '$(COMMIT_EPOCH)' || { echo "release: no commit to take the time from" >&2; exit 1; }
	date=$$(TZ=UTC0 git log -1 --date=format-local:%Y-%m-%dT%H:%M:%SZ --format=%cd) && \
	VERSION='$(VERSION)' SOURCE_DATE_EPOCH=$(COMMIT_EPOCH) COMMIT_DATE=$$date goreleaser release --snapshot --clean
	mkdir -p $(RELEASE_DIR)
	cp $(DIST)/goreleaser/mill_$(VERSION)_*.tar.gz $(DIST)/goreleaser/mill_$(VERSION)_*.cdx.json $(DIST)/goreleaser/SHA256SUMS $(RELEASE_DIR)/
	for arch in amd64 arm64; do \
	  $(MAKE) --no-print-directory unpack-$$arch VERSION='$(VERSION)' && \
	  $(call rpm,$$arch,$(RELEASE_DIR)) || exit 1; \
	done
	cd $(RELEASE_DIR) && $(SHA256SUM) mill-*.rpm >> SHA256SUMS

# A release's linux archive for one architecture, unpacked into dist/stage
# where the rpm reads a staged tree from. The archive is the one
# dist/release holds for VERSION.
unpack-%:
	rm -rf $(STAGE)
	mkdir -p $(STAGE)
	tar -xzf $(RELEASE_DIR)/mill_$(VERSION)_linux_$*.tar.gz -C $(STAGE)

# What packaging/Containerfile copies for one architecture, in
# dist/image/<arch>: built from source for the main-branch image
# (image-tree-%), or unpacked from the release's own linux archive for the
# release image (release-image-tree-%), so that image holds the bytes the
# release attests. Both architectures sit side by side, so one buildx run
# builds the multi-arch image.
image-tree-%: stage-%
	rm -rf $(DIST)/image/$*
	mkdir -p $(DIST)/image
	cp -R $(STAGE) $(DIST)/image/$*

release-image-tree-%:
	rm -rf $(DIST)/image/$*
	mkdir -p $(DIST)/image/$*
	tar -xzf $(RELEASE_DIR)/mill_$(VERSION)_linux_$*.tar.gz -C $(DIST)/image/$*

# The compose file a release carries: contrib/docker-compose.yaml with the
# mill service's image line naming IMAGE, the released image as
# <version>@sha256:<digest>, and every other line as it is. IMAGE is known
# only once the image has been pushed, so this is not part of `make
# release`, which also empties the directory: render it afterwards.
# FORCE, because a file left by an earlier IMAGE is not this one's.
$(RELEASE_DIR)/docker-compose.yaml: IMAGE ?=
$(RELEASE_DIR)/docker-compose.yaml: contrib/docker-compose.yaml FORCE
	@printf '%s\n' '$(IMAGE)' | \
	  grep -Eqx 'ghcr\.io/steading-ai/mill:[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?@sha256:[0-9a-f]{64}' || \
	  { echo "$@: IMAGE must be ghcr.io/steading-ai/mill:<version>@sha256:<64 hex>, not '$(IMAGE)'" >&2; exit 1; }
	@mkdir -p $(@D)
	@awk -v image='$(IMAGE)' ' \
	  /^ *image: *[$$][{]MILL_IMAGE/ { sub(/image:.*/, "image: " image); pinned++ } \
	  { print } \
	  END { if (pinned != 1) { print "$@: $< has " (pinned + 0) " image lines reading MILL_IMAGE, not one" > "/dev/stderr"; exit 1 } }' \
	  $< > $@ || { rm -f $@; exit 1; }

FORCE:

# The image tags a release of VERSION sets, one per line, given the v*
# tags in the repository. Always the version itself, which never moves,
# and edge unless a later version is tagged, so edge only moves forward.
# A release is a plain X.Y.Z. Any other version, such as one with a
# pre-release part or the build metadata every development build has, is
# not a release: the target fails and prints no tag. stable, latest and
# X.Y move on pkgs.stead.ing's promotion, which no release does
# (docs/adrs/019-releases.md).
#
# The tags are read from git, so they must have been fetched: without
# them every release would move edge.
image-tags:
	@tags=$$(git tag --list 'v*') || exit 1; \
	printf '%s\n' "$$tags" | awk -v version='$(VERSION)' ' \
	  BEGIN { \
	    release = version ~ /^[0-9]+\.[0-9]+\.[0-9]+$$/; \
	    split(version, v, "."); major = v[1] + 0; minor = v[2] + 0; patch = v[3] + 0; \
	    if (release) print version \
	  } \
	  release && /^v[0-9]+\.[0-9]+\.[0-9]+$$/ { \
	    split(substr($$0, 2), t, "."); a = t[1] + 0; b = t[2] + 0; c = t[3] + 0; \
	    if (a > major || (a == major && (b > minor || (b == minor && c > patch)))) later = 1 \
	  } \
	  END { \
	    if (!release) { \
	      print "image-tags: " version " is not a release version, which is a plain X.Y.Z" > "/dev/stderr"; exit 1 \
	    } else if (!later) print "edge" \
	  }'

clean:
	rm -f $(BINARY)
	rm -rf $(DIST) sidecar/dist

# Development database. See compose.yaml.

# .env carries the development credentials and is gitignored. Seed it from the
# example on a fresh clone so db-up works out of the box.
.env:
	cp .env.example .env

# Start PostgreSQL and block until it accepts TCP connections.
db-up: .env
	$(COMPOSE) up -d --wait --wait-timeout 30

# Stop the stack. The data volume survives; `podman compose down -v` removes it.
db-down:
	$(COMPOSE) down

# Apply every pending migration to the development database. The service and
# the specs embed the same files; this is for working on the schema by hand.
# DATABASE_URL comes from .env.
db-migrate: db-up
	@set -a && . ./.env && set +a && \
	  goose -dir $(MIGRATIONS) postgres "$$DATABASE_URL" up

# Drop and recreate the development database inside the running container.
# Credentials resolve from the container's environment, so this file never
# needs to read .env.
db-reset: db-up
	$(COMPOSE) exec -T postgres sh -euc '\
	  psql -v ON_ERROR_STOP=1 -U "$$POSTGRES_USER" -d postgres \
	    -c "DROP DATABASE IF EXISTS $$POSTGRES_DB WITH (FORCE)" \
	    -c "CREATE DATABASE $$POSTGRES_DB"'
