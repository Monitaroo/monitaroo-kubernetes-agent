# Construction et essais de l'agent Monitaroo pour Kubernetes.
# Sans Go installé, les commandes passent par l'image Docker officielle épinglée ici.

GO_IMAGE ?= golang:1.27.3-bookworm
# Une seule version pour l'agent, son image et son chart.
VERSION  := $(shell sed -n 's/^version: //p' chart/Chart.yaml)
DIST     := dist

ifeq ($(shell command -v go 2>/dev/null),)
GO := docker run --rm -e CGO_ENABLED=0 -v $(CURDIR):/src -w /src \
	-v monitaroo-agent-gocache:/root/.cache -v monitaroo-agent-gomod:/go/pkg/mod $(GO_IMAGE) go
else
GO := CGO_ENABLED=0 go
endif

.PHONY: test coverage e2e dist clean

test:
	$(GO) vet ./...
	$(GO) test -count=1 ./...

# Le chiffre du README : toutes les instructions de cmd/ et d'internal/.
coverage:
	@mkdir -p $(DIST)
	$(GO) test -count=1 -coverpkg=./cmd/...,./internal/... -coverprofile=$(DIST)/coverage.out ./cmd/... ./internal/...
	$(GO) tool cover -func=$(DIST)/coverage.out | tail -1

# Un vrai Kubernetes (k3s) dans un conteneur, le chart et une fausse API. Docker et helm requis, 8 minutes environ.
e2e:
	test/e2e/run.sh

# Les deux façons d'installer l'agent : le chart Helm, et un manifeste pour kubectl qui lit son jeton dans un Secret
# « monitaroo-agent » créé à part. Il faut helm.
dist:
	@mkdir -p $(DIST)
	helm lint --quiet chart --set token=x
	helm package chart --destination $(DIST)
	helm template monitaroo-agent chart --namespace monitaroo --set existingSecret=monitaroo-agent > $(DIST)/monitaroo-agent-$(VERSION).yaml

clean:
	rm -f $(DIST)/coverage.out $(DIST)/monitaroo-agent-*
