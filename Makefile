# Construction et essais de l'agent Monitaroo pour Kubernetes.
# Sans Go installé, les commandes passent par l'image Docker officielle épinglée ici.

GO_IMAGE ?= golang:1.27.3-bookworm
# Une seule version pour l'agent, son image et son chart.
VERSION  := $(shell sed -n 's/^version: //p' chart/Chart.yaml)
DIST     := dist
CHART    := monitaroo-agent-$(VERSION).tgz
MANIFEST := monitaroo-agent-$(VERSION).yaml
IMAGE    := $(shell sed -n 's/^  repository: //p' chart/values.yaml)
LANDING  ?= ../landing
PUBLIC   := $(LANDING)/public

ifeq ($(shell command -v go 2>/dev/null),)
GO := docker run --rm -e CGO_ENABLED=0 -v $(CURDIR):/src -w /src \
	-v monitaroo-agent-gocache:/root/.cache -v monitaroo-agent-gomod:/go/pkg/mod $(GO_IMAGE) go
else
GO := CGO_ENABLED=0 go
endif

.PHONY: test coverage e2e dist landing landing-check clean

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
	helm template monitaroo-agent chart --namespace monitaroo --set existingSecret=monitaroo-agent > $(DIST)/$(MANIFEST)

# Publication sur la landing, servie sur https://monitaroo.com : le dépôt Helm (/charts), le manifeste pour kubectl et
# la dernière version (/kubernetes). À lancer une fois l'image publiée par la CI. Rien n'est commité, la landing se
# déploie à son push.
# Une version publiée ne change jamais. helm package date ses archives : on compare leur contenu, et l'archive déjà
# publiée reste en place.
landing: landing-check dist
	@mkdir -p $(PUBLIC)/charts $(PUBLIC)/kubernetes/$(VERSION)
	@if [ -f $(PUBLIC)/charts/$(CHART) ]; then \
		rm -rf $(DIST)/compare && mkdir -p $(DIST)/compare/publie $(DIST)/compare/nouveau; \
		tar -xzf $(PUBLIC)/charts/$(CHART) -C $(DIST)/compare/publie; \
		tar -xzf $(DIST)/$(CHART) -C $(DIST)/compare/nouveau; \
		diff -r $(DIST)/compare/publie $(DIST)/compare/nouveau || { \
			echo "la version $(VERSION) est déjà publiée avec un autre contenu : augmentez la version"; \
			echo "(ou supprimez $(PUBLIC)/charts/$(CHART) si elle n'a jamais été déployée)"; exit 1; }; \
	else \
		rm -rf $(DIST)/index && mkdir -p $(DIST)/index && cp $(DIST)/$(CHART) $(DIST)/index/; \
		helm repo index $(DIST)/index --merge $(PUBLIC)/charts/index.yaml; \
		cp $(DIST)/index/$(CHART) $(DIST)/index/index.yaml $(PUBLIC)/charts/; \
	fi
	cp $(DIST)/$(MANIFEST) $(PUBLIC)/kubernetes/$(VERSION)/monitaroo-agent.yaml
	cp $(DIST)/$(MANIFEST) $(PUBLIC)/kubernetes/monitaroo-agent.yaml
	printf '%s\n' "$(VERSION)" > $(PUBLIC)/kubernetes/latest
	@echo "Publié dans $(PUBLIC) : il reste à commiter et pousser la landing."

# Vérifié avant de toucher à la landing. Sans son image, un chart publié n'installerait qu'un pod en erreur.
landing-check:
	@echo "$(VERSION)" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$$' || { echo "version $(VERSION) refusée : x.y.z attendu"; exit 1; }
	@test -d $(PUBLIC) || { echo "landing introuvable : $(LANDING)"; exit 1; }
	@grep -q '^## \[$(VERSION)\]' CHANGELOG.md || { echo "CHANGELOG.md n'a pas d'entrée pour $(VERSION) : ajoutez-la avant de publier"; exit 1; }
	@docker manifest inspect $(IMAGE):$(VERSION) >/dev/null 2>&1 || { echo "l'image $(IMAGE):$(VERSION) n'est pas publiée : poussez d'abord le tag v$(VERSION)"; exit 1; }

clean:
	rm -rf $(DIST)/coverage.out $(DIST)/monitaroo-agent-* $(DIST)/index $(DIST)/compare
