ifneq (,$(wildcard .env))
include .env
export
endif

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
VERSION := $(VERSION)
export VERSION
REVISION ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
REVISION := $(REVISION)
export REVISION
LDFLAGS := -X main.version=$(VERSION)

.PHONY: env build run-server run-worker migrate docker-build k8s-check k8s-namespace k8s-ingress k8s-metrics k8s-image k8s-deps k8s-deploy k8s-monitoring k8s-up k8s-down k8s-status k8s-load helm-check helm-scan up up-deps down logs test test-integration test-alerts cover lint load clean

env:
	@test ! -e .env || { echo ".env already exists" >&2; exit 1; }
	@awk '/^[A-Z_]+_PASSWORD=$$/ { cmd = "openssl rand -hex 24"; cmd | getline p; close(cmd); $$0 = $$0 p } { print }' .env.example > .env
	@echo "created .env with random passwords"

build:
	go build -ldflags "$(LDFLAGS)" -o bin/server ./cmd/server
	go build -ldflags "$(LDFLAGS)" -o bin/worker ./cmd/worker
	go build -ldflags "$(LDFLAGS)" -o bin/migrate ./cmd/migrate

run-server:
	go run ./cmd/server

run-worker:
	go run ./cmd/worker

migrate:
	go run ./cmd/migrate

docker-build:
	docker compose build

KUBE_CONTEXT ?= docker-desktop
KIND_NODE ?= desktop-control-plane
INGRESS_NGINX_CHART_VERSION ?= 4.15.1
METRICS_SERVER_CHART_VERSION ?= 3.14.0
KUBE_PROMETHEUS_STACK_CHART_VERSION ?= 94.2.0
KUBECTL := kubectl --context $(KUBE_CONTEXT)
HELM := helm --kube-context $(KUBE_CONTEXT)
HELM_INSTALL := $(HELM) upgrade --install --wait --timeout 10m

k8s-check:
	@current=$$(kubectl config current-context 2>/dev/null); \
	test "$$current" = "$(KUBE_CONTEXT)" || { echo "current kube context is '$$current', expected '$(KUBE_CONTEXT)': switch with kubectl config use-context and pass KUBE_CONTEXT=" >&2; exit 1; }

k8s-namespace: k8s-check
	$(KUBECTL) apply -f deploy/k8s/namespace.yaml

k8s-ingress: k8s-check
	helm repo add ingress-nginx https://kubernetes.github.io/ingress-nginx --force-update
	$(HELM_INSTALL) ingress-nginx ingress-nginx/ingress-nginx --version $(INGRESS_NGINX_CHART_VERSION) \
		--namespace ingress-nginx --create-namespace -f deploy/k8s/ingress-nginx-values.yaml

k8s-metrics: k8s-check
	helm repo add metrics-server https://kubernetes-sigs.github.io/metrics-server/ --force-update
	$(HELM_INSTALL) metrics-server metrics-server/metrics-server --version $(METRICS_SERVER_CHART_VERSION) \
		--namespace kube-system -f deploy/k8s/metrics-server-values.yaml

k8s-image:
	docker build -f docker/Dockerfile --build-arg VERSION=$(VERSION) --build-arg REVISION=$(REVISION) -t gophprofile:$(VERSION) .
	@if docker inspect $(KIND_NODE) >/dev/null 2>&1; then \
		echo "importing gophprofile:$(VERSION) into $(KIND_NODE)"; \
		set -o pipefail; docker save gophprofile:$(VERSION) | docker exec -i $(KIND_NODE) ctr -n k8s.io images import -; \
	else \
		echo "warning: node container $(KIND_NODE) not found, image was not imported into the cluster" >&2; \
	fi

k8s-deps: k8s-namespace
	$(HELM_INSTALL) gophprofile-deps deploy/helm/gophprofile-deps --namespace gophprofile-deps \
		--set metrics.serviceMonitor.enabled=true

k8s-deploy: k8s-namespace
	$(HELM_INSTALL) gophprofile deploy/helm/gophprofile --namespace gophprofile \
		-f deploy/helm/gophprofile/values-dev.yaml --set image.tag=$(VERSION)

k8s-monitoring: k8s-check
	@test -n "$$GRAFANA_ADMIN_PASSWORD" || { echo "GRAFANA_ADMIN_PASSWORD is empty: run make env or set it in .env" >&2; exit 1; }
	$(KUBECTL) create namespace monitoring --dry-run=client -o yaml | $(KUBECTL) apply -f -
	@bash -o pipefail -c 'printf "admin-user=admin\nadmin-password=%s\n" "$$GRAFANA_ADMIN_PASSWORD" | \
		$(KUBECTL) --namespace monitoring create secret generic grafana-admin --from-env-file=/dev/stdin \
		--dry-run=client -o yaml | $(KUBECTL) apply -f -'
	helm repo add prometheus-community https://prometheus-community.github.io/helm-charts --force-update
	$(HELM_INSTALL) monitoring prometheus-community/kube-prometheus-stack --version $(KUBE_PROMETHEUS_STACK_CHART_VERSION) \
		--namespace monitoring -f deploy/k8s/monitoring-values.yaml

k8s-up:
	$(MAKE) k8s-monitoring
	$(MAKE) k8s-ingress k8s-metrics k8s-image k8s-deps
	$(MAKE) k8s-deploy

k8s-down: k8s-check
	@uninstall_if_present() { \
		if output=$$($(HELM) uninstall "$$1" --namespace "$$1" --wait --timeout 10m 2>&1); then \
			printf '%s\n' "$$output"; \
		else \
			status=$$?; \
			case "$$output" in \
				"Error: uninstall: Release not loaded: $$1: release: not found") printf 'release "%s" already absent\n' "$$1" ;; \
				*) printf '%s\n' "$$output" >&2; return "$$status" ;; \
			esac; \
		fi; \
	}; \
	uninstall_if_present gophprofile && uninstall_if_present gophprofile-deps

APP_CHART := deploy/helm/gophprofile
DEPS_CHART := deploy/helm/gophprofile-deps
KUBECONFORM_IMAGE ?= ghcr.io/yannh/kubeconform:v0.8.0
KUBERNETES_VERSION ?= 1.36.7
CRDS_CATALOG_REF ?= b50f3fbc45169a14b6d2d3f767b32fd96ef4a3fa
KUBECONFORM := docker run --rm -i $(KUBECONFORM_IMAGE) -strict -summary -kubernetes-version $(KUBERNETES_VERSION) \
	-schema-location default \
	-schema-location 'https://raw.githubusercontent.com/datreeio/CRDs-catalog/$(CRDS_CATALOG_REF)/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json'
HELM_CHECK_SECRETS := --set secret.databaseDSN=postgres://check:check@postgres:5432/gophprofile \
	--set secret.amqpURL=amqp://check:check@rabbitmq:5672/ --set secret.s3AccessKey=check --set secret.s3SecretKey=check

helm-check:
	@set -e; check() { \
		echo "== $$*"; \
		helm lint --strict "$$@"; \
		manifests=$$(helm template check "$$@"); \
		printf '%s\n' "$$manifests" | $(KUBECONFORM); \
	}; \
	check $(APP_CHART) $(HELM_CHECK_SECRETS); \
	check $(APP_CHART) -f $(APP_CHART)/values-dev.yaml $(HELM_CHECK_SECRETS); \
	check $(APP_CHART) -f $(APP_CHART)/values-prod.yaml; \
	if output=$$(helm template check $(APP_CHART) $(HELM_CHECK_SECRETS) --set-string config.ADDRESS=:18080 2>&1); then \
		echo 'expected Helm to reject config.ADDRESS=:18080' >&2; exit 1; \
	fi; \
	case "$$output" in *'schema(s)'*config[./]ADDRESS*) ;; *) printf '%s\n' "$$output" >&2; exit 1 ;; esac; \
	check $(DEPS_CHART); \
	check $(DEPS_CHART) --set metrics.serviceMonitor.enabled=true

TRIVY_IMAGE ?= ghcr.io/aquasecurity/trivy:0.69.3
HELM_SCAN_DIR := bin/helm-scan

helm-scan:
	@mkdir -p $(HELM_SCAN_DIR)
	helm template gophprofile $(APP_CHART) -f $(APP_CHART)/values-dev.yaml $(HELM_CHECK_SECRETS) > $(HELM_SCAN_DIR)/app-dev.yaml
	helm template gophprofile $(APP_CHART) -f $(APP_CHART)/values-prod.yaml > $(HELM_SCAN_DIR)/app-prod.yaml
	helm template gophprofile-deps $(DEPS_CHART) > $(HELM_SCAN_DIR)/deps.yaml
	docker run --rm -v "$(CURDIR)/$(HELM_SCAN_DIR):/manifests:ro" $(TRIVY_IMAGE) config --quiet --severity HIGH,CRITICAL --exit-code 1 /manifests

k8s-status: k8s-check
	$(KUBECTL) get pods,svc,ingress,hpa,pvc --namespace gophprofile
	$(KUBECTL) get pods,svc,pvc --namespace gophprofile-deps
	$(KUBECTL) get svc --namespace ingress-nginx
	$(KUBECTL) get pods --namespace monitoring

k8s-load:
	scripts/k8s-load.sh

up:
	docker compose up -d --build

up-deps:
	docker compose up -d postgres rabbitmq minio

down:
	docker compose down

logs:
	docker compose logs -f server worker

test:
	go test -race ./...

test-integration:
	go test -race -tags integration ./...

PROMETHEUS_IMAGE ?= prom/prometheus:v3.15.1

ALERTMANAGER_IMAGE ?= prom/alertmanager:v0.34.2
PROMETHEUS_RULES_MOUNTS := -v "$(CURDIR)/deploy/prometheus/prometheus.yml:/etc/prometheus/prometheus.yml:ro" \
	-v "$(CURDIR)/deploy/prometheus/alerts_test.yml:/etc/prometheus/alerts_test.yml:ro" \
	-v "$(CURDIR)/$(APP_CHART)/files/alerts.yml:/etc/prometheus/alerts.yml:ro"

test-alerts:
	docker run --rm $(PROMETHEUS_RULES_MOUNTS) --entrypoint promtool $(PROMETHEUS_IMAGE) check config /etc/prometheus/prometheus.yml
	docker run --rm -v "$(CURDIR)/deploy/alertmanager:/config:ro" --entrypoint amtool $(ALERTMANAGER_IMAGE) check-config /config/alertmanager.yml
	docker run --rm $(PROMETHEUS_RULES_MOUNTS) --entrypoint promtool $(PROMETHEUS_IMAGE) test rules /etc/prometheus/alerts_test.yml

cover:
	go test -race -coverprofile=cover.out $$(go list ./... | grep -v /cmd/)
	go tool cover -func=cover.out | tail -1

lint:
	golangci-lint run

load:
	scripts/load.sh

clean:
	rm -rf bin cover.out
