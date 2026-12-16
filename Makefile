# Tenantry — single entry point for dev/test/deploy (IMPLEMENTATION-PLAN §10).
# Targets grow with the milestones: backend, web portal, cluster.
SHELL := /bin/bash
ROOT  := $(shell pwd)

BACKEND := $(ROOT)/backend
WEB     := $(ROOT)/web
COMPOSE := $(ROOT)/deploy/compose/docker-compose.dev.yml

DATABASE_URL ?= postgres://tenantry:tenantry@localhost:5432/tenantry?sslmode=disable
export DATABASE_URL
# Tests create and drop their own database on this server; they never touch DATABASE_URL's data.
TEST_DATABASE_URL ?= $(DATABASE_URL)
export TEST_DATABASE_URL
# Logs are JSON by default (for the cluster); text reads better in a terminal.
TENANTRY_LOG_FORMAT ?= text
export TENANTRY_LOG_FORMAT

.PHONY: help
help: ## Show targets
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  %-12s %s\n", $$1, $$2}'

.PHONY: dev-up dev-down
dev-up: ## Start local PostgreSQL
	docker compose -f $(COMPOSE) up -d
dev-down: ## Stop local PostgreSQL and delete its volume
	docker compose -f $(COMPOSE) down -v

.PHONY: migrate-up migrate-down migrate-status
migrate-up: ## Apply every pending migration
	cd $(BACKEND) && go run ./cmd/tenantry-migrate up
migrate-down: ## Roll back the last migration
	cd $(BACKEND) && go run ./cmd/tenantry-migrate down
migrate-status: ## Show which migrations are applied
	cd $(BACKEND) && go run ./cmd/tenantry-migrate status

.PHONY: seed
# The lab's endpoints (deploy/cluster/env.sh); override for another cluster.
SEED_FLAGS ?= --proxy-endpoint https://kube-a.tenantry.site --console-url https://console-a.tenantry.site --apps-domain mvp.tenantry.site
seed: ## Seed cluster-a, its pools and the onboarding policy; safe to re-run
	cd $(BACKEND) && go run ./cmd/tenantry-seed $(SEED_FLAGS)

.PHONY: run-api run-worker run-web web-install web-check
web-install: ## Install the portal's npm packages, exactly as locked
	cd $(WEB) && npm ci
run-web: ## Run the portal on http://localhost:5173 (proxies /api and /auth to make run-api)
	cd $(WEB) && npm run dev
web-check: ## Type check, lint, unit tests and production build of the portal
	cd $(WEB) && npm run typecheck && npm run lint && npm test && npx vite build
# Local logins go through the lab's Keycloak and land on the Vite dev server
# (IMPLEMENTATION-PLAN §10). The portal client secret and a session key stay
# outside the repo, in DEV_SECRETS:
#   TENANTRY_OIDC_CLIENT_SECRET=<secret of the portal client>
#   TENANTRY_SESSION_KEY=<openssl rand -base64 32>
DEV_SECRETS ?= $(HOME)/.config/tenantry/dev.env
TENANTRY_OIDC_ISSUER ?= https://auth.tenantry.site/realms/tenantry
TENANTRY_PUBLIC_URL ?= http://localhost:5173
run-api: ## Run the Platform API locally (secrets from DEV_SECRETS)
	@test -f $(DEV_SECRETS) || { echo "missing $(DEV_SECRETS), see the comment above run-api in the Makefile"; exit 1; }
	cd $(BACKEND) && set -a && . $(DEV_SECRETS) && set +a && \
		TENANTRY_OIDC_ISSUER=$(TENANTRY_OIDC_ISSUER) TENANTRY_PUBLIC_URL=$(TENANTRY_PUBLIC_URL) go run ./cmd/tenantry-api
# groupsync also needs TENANTRY_KEYCLOAK_URL and TENANTRY_KEYCLOAK_CLIENT_SECRET (tenantry-sync's).
WORKER_LOOPS ?= provisioning,housekeeping
run-worker: ## Run the worker loops locally (outbox events are only logged; no cluster yet)
	cd $(BACKEND) && go run ./cmd/tenantry-worker --loops=$(WORKER_LOOPS)

.PHONY: e2e
.PHONY: demo-preflight demo-reset demo-clean-e2e demo-purge-test-data
demo-preflight: ## Is the lab ready for the defence demo? Read only; VERIFY=1 also runs cluster-verify (deploy/demo)
	deploy/demo/preflight.py $(if $(VERIFY),--verify)
demo-reset: ## Back to before the demo: removes the organization acme only; prints the plan unless CONFIRM=acme (deploy/demo)
	deploy/demo/reset.py $(if $(CONFIRM),--confirm $(CONFIRM))
demo-clean-e2e: ## Rejects pending e2e*/optest* requests and removes the grants of e2e*/optest* orgs; prints the plan unless CONFIRM=e2e (deploy/demo)
	deploy/demo/clean-e2e.py $(if $(CONFIRM),--confirm $(CONFIRM))
demo-purge-test-data: ## Hard purge of e2e*/optest* orgs and accounts (DB, Keycloak); lists cluster leftovers; a plan unless CONFIRM=e2e (deploy/demo)
	deploy/demo/purge.py $(if $(CONFIRM),--confirm $(CONFIRM))

e2e: ## End-to-end tests of the portal on the lab (signs up test accounts e2e*; E2E_SLOW=1 adds the 5-minute refresh test)
	deploy/cluster/e2e.sh

.PHONY: load-test load-test-check bench-a1 bench-f1 bench-f2
load-test: ## Load on the platform API with k6 (ADR-0021): LOAD=dry (1 VU, 30 s) or LOAD=full (10->100 VUs, ~16 min, after a probe of the network path); web/e2e/load.spec.ts
	@test "$(LOAD)" = dry -o "$(LOAD)" = full || { echo "set LOAD=dry or LOAD=full"; exit 2; }
	LOAD=$(LOAD) deploy/cluster/e2e.sh load.spec.ts
bench-a1: ## Benchmark A1: BENCH_N Shared Workspaces one at a time, run on BENCH_RUNNER (ssh) next to the cluster; needs BENCH_APISERVER, BENCH_OUT (web/e2e/bench.spec.ts)
	BENCH=a1 deploy/cluster/e2e.sh bench.spec.ts
bench-f1: ## Benchmark F1: test/load/api.js at BENCH_LEVELS of VUs, k6 on BENCH_RUNNER, BENCH_REPS times; the API at 1 replica; needs BENCH_OUT (web/e2e/bench.spec.ts)
	BENCH=f1 deploy/cluster/e2e.sh bench.spec.ts
bench-f2: ## Benchmark F2: as bench-f1 with the API at 2 replicas (set with helm before)
	BENCH=f2 deploy/cluster/e2e.sh bench.spec.ts
load-test-check: ## Offline check of test/load/api.js against a stand-in API (docker, no lab), and of a1.py's condition timing
	test/load/mock.py
	python3 test/load/test_a1.py

.PHONY: keycloak-live-test
keycloak-live-test: ## Check the Keycloak client against the lab's Keycloak, as tenantry-sync (after make deploy)
	deploy/cluster/keycloak-live-test.sh

.PHONY: cluster-up cluster-verify
cluster-up: ## Build the cluster foundation on the lab (deploy/cluster); safe to re-run
	deploy/cluster/up.sh
cluster-verify: ## Check the cluster foundation
	deploy/cluster/verify.sh

.PHONY: deploy
deploy: ## Install or upgrade the Tenantry charts on the lab (values in deploy/cluster/values)
	deploy/cluster/deploy.sh

.PHONY: image chart-lint
# The chart's required values, with placeholders.
CHART_LINT_SET := --set database.existingSecret=lint --set api.auth.existingSecret=lint \
	--set worker.groupsync.keycloak.url=http://keycloak.example \
	--set api.auth.issuer=https://auth.example.com/realms/tenantry --set api.auth.publicURL=https://portal.example.com
IMAGE ?= tenantry/backend:dev
WEB_LINT_SET := --set ingress.host=portal.example.com --set ingress.clusterIssuer=lint
image: ## Build the backend and portal images (make deploy builds and loads them itself)
	docker build -f deploy/Dockerfile.backend -t $(IMAGE) $(ROOT)
	docker build -f deploy/Dockerfile.web -t tenantry/web:dev $(WEB)
chart-lint: ## Lint and render the charts
	helm lint deploy/charts/tenantry-backend $(CHART_LINT_SET)
	helm template tenantry deploy/charts/tenantry-backend $(CHART_LINT_SET) >/dev/null
	@# tenantry-sync's secret manages every Keycloak user: only the group sync Deployment may get it.
	helm template tenantry deploy/charts/tenantry-backend $(CHART_LINT_SET) | python3 -c 'import sys; \
		docs = [d for d in sys.stdin.read().split("\n---") if "tenantry-keycloak-sync" in d]; \
		sys.exit(None if len(docs) == 1 and "name: tenantry-worker-groupsync" in docs[0] else "only tenantry-worker-groupsync may get the Keycloak sync secret")'
	@# The provisioning worker may touch the tenantry.io CRs and nothing else (architecture/06 §7).
	helm template tenantry deploy/charts/tenantry-backend $(CHART_LINT_SET) | python3 -c 'import sys, yaml; \
		rules = [r for d in yaml.safe_load_all(sys.stdin) if d and d["kind"] == "ClusterRole" for r in d["rules"]]; \
		assert rules and all(r["apiGroups"] == ["tenantry.io"] and "*" not in r["verbs"] and not any("/" in x or x == "*" for x in r["resources"]) for r in rules), \
			"the backend ClusterRole reaches beyond the tenantry.io CRs"'
	helm template tenantry deploy/charts/tenantry-backend $(CHART_LINT_SET) --set seed.enabled=true \
		--set seed.proxyEndpoint=https://kube.example.com --set seed.consoleURL=https://console.example.com --set seed.appsDomain=apps.example.com >/dev/null
	helm lint deploy/charts/tenantry-web $(WEB_LINT_SET)
	helm template tenantry-web deploy/charts/tenantry-web $(WEB_LINT_SET) >/dev/null

.PHONY: generate build fmt fmt-check vet lint test
generate: operator-generate ## Regenerate code: the operator's CRDs, then the backend and TypeScript from openapi/tenantry.v1.yaml (commit the result)
	cd $(BACKEND) && go generate ./...
	cd $(WEB) && npm run --silent generate
build: ## Build every backend binary into bin/
	cd $(BACKEND) && go build -o $(ROOT)/bin/ ./cmd/...
fmt: ## gofmt
	cd $(BACKEND) && gofmt -l -w .
vet: ## go vet
	cd $(BACKEND) && go vet ./...
fmt-check: ## Fail if any Go file is not gofmt-formatted
	@cd $(BACKEND) && files=$$(gofmt -l .) && if [ -n "$$files" ]; then echo "not gofmt-formatted (run make fmt):"; echo "$$files"; exit 1; fi
lint: fmt-check vet ## gofmt check, vet, then golangci-lint if installed
	@if command -v golangci-lint >/dev/null; then cd $(BACKEND) && golangci-lint run ./...; else echo "golangci-lint not installed; ran go vet only"; fi
test: ## Tests (migration tests need PostgreSQL: make dev-up)
	cd $(BACKEND) && go test -race -count=1 ./...

# ---- operator (IMPLEMENTATION-PLAN M6) -------------------------------------
OPERATOR       := $(ROOT)/operator
OPERATOR_CHART := $(ROOT)/deploy/charts/tenantry-operator
# envtest's kube-apiserver and etcd, the version of the lab (setup-envtest list).
ENVTEST_K8S_VERSION ?= 1.36.2

.PHONY: operator-generate operator-fmt-check operator-vet operator-lint operator-test operator-build operator-image operator-chart-lint
operator-generate: ## Regenerate deepcopy, CRDs and the operator's ClusterRole, and copy them into its chart (commit the result)
	cd $(OPERATOR) && go tool controller-gen object paths=./api/...
	cd $(OPERATOR) && go tool controller-gen crd rbac:roleName=tenantry-operator paths=./... \
		output:crd:artifacts:config=config/crd/bases output:rbac:artifacts:config=config/rbac
	rm -f $(OPERATOR_CHART)/files/crds/*.yaml
	cp $(OPERATOR)/config/crd/bases/*.yaml $(OPERATOR_CHART)/files/crds/
	cp $(OPERATOR)/config/rbac/role.yaml $(OPERATOR_CHART)/files/role.yaml
operator-fmt-check: ## Fail if any operator Go file is not gofmt-formatted
	@cd $(OPERATOR) && files=$$(gofmt -l .) && if [ -n "$$files" ]; then echo "not gofmt-formatted:"; echo "$$files"; exit 1; fi
operator-vet: ## go vet of the operator
	cd $(OPERATOR) && go vet ./...
operator-lint: operator-fmt-check operator-vet ## gofmt check, vet, then golangci-lint if installed
	@# The backend imports api/v1alpha1: it must not pull controller-runtime in (IMPLEMENTATION-PLAN §2.1).
	@cd $(OPERATOR) && if go list -deps ./api/... | grep -q '^sigs.k8s.io/controller-runtime'; then echo "api/v1alpha1 imports controller-runtime"; exit 1; fi
	@if command -v golangci-lint >/dev/null; then cd $(OPERATOR) && golangci-lint run ./...; else echo "golangci-lint not installed; ran go vet only"; fi
operator-test: ## Operator tests, envtest included (downloads kube-apiserver and etcd once)
	cd $(OPERATOR) && KUBEBUILDER_ASSETS="$$(go tool setup-envtest use $(ENVTEST_K8S_VERSION) -p path)" go test -race -count=1 ./...
operator-build: ## Build the operator into bin/
	cd $(OPERATOR) && go build -o $(ROOT)/bin/tenantry-operator ./cmd/manager
operator-image: ## Build the operator image
	docker build -f deploy/Dockerfile.operator -t tenantry/operator:dev $(OPERATOR)
operator-chart-lint: ## Lint and render the operator chart, and check its RBAC and CRDs
	helm lint $(OPERATOR_CHART)
	@# Routes use the wildcard certificate (architecture/06 §7).
	@helm template tenantry-operator $(OPERATOR_CHART) | python3 -c 'import sys, yaml; \
		docs = [d for d in yaml.safe_load_all(sys.stdin) if d]; \
		roles = [d for d in docs if d["kind"] == "ClusterRole"]; \
		operator, = (d for d in roles if d["metadata"]["name"] == "tenantry-operator"); \
		proxy, = (d for d in roles if d["metadata"]["name"] == "tenantry-proxy"); \
		crds = [d for d in docs if d["kind"] == "CustomResourceDefinition"]; \
		assert operator["rules"], "no rules in the operator ClusterRole"; \
		assert not any("aggregationRule" in role for role in (operator, proxy)), "operator and proxy ClusterRoles may not aggregate rules"; \
		forbidden = {"secrets", "certificates", "certificatesigningrequests", "signers"}; \
		assert not any("*" in r["verbs"] or any("*" in res or res.split("/")[0] in forbidden for res in r.get("resources", [])) for r in operator["rules"]), "the operator may not touch Secrets or certificates or use wildcard verbs or resources"; \
		read = {"get", "list", "watch"}; \
		allowed = {("authentication.k8s.io", "tokenreviews"): {"create"}, ("", "users"): {"impersonate"}, ("", "groups"): {"impersonate"}, ("tenantry.io", "platformworkspaces"): read, ("", "namespaces"): read}; \
		assert all(r.get("apiGroups") and r.get("resources") and r.get("verbs") and not r.get("nonResourceURLs") for r in proxy["rules"]), "proxy rules must apply only to API resources"; \
		actual = {(group, res, verb) for r in proxy["rules"] for group in r["apiGroups"] for res in r["resources"] for verb in r["verbs"]}; \
		expected = {(group, res, verb) for (group, res), verbs in allowed.items() for verb in verbs}; \
		assert actual == expected, "proxy permissions mismatch: unexpected %s, missing %s" % (sorted(actual - expected), sorted(expected - actual)); \
		assert len(crds) == 4 and all(c["metadata"]["annotations"].get("helm.sh/resource-policy") == "keep" for c in crds), "want 4 CRDs, each kept on uninstall"; \
		assert all(c["spec"]["scope"] == "Cluster" for c in crds), "every tenantry.io CRD is cluster-scoped"; \
		sas = sorted(d["metadata"]["name"] for d in docs if d["kind"] == "ServiceAccount"); \
		assert sas == ["tenantry-operator", "tenantry-proxy", "tenantry-proxy-probe"], "want operator, proxy, and probe ServiceAccounts, got %s" % sas; \
		bound = [(s["kind"], s["name"], d["roleRef"]["kind"], d["roleRef"]["name"]) for d in docs if d["kind"] in ("RoleBinding", "ClusterRoleBinding") for s in d.get("subjects", [])]; \
		native_bindings = {("ServiceAccount", "tenantry-proxy", "ClusterRole", "tenantry-proxy"), ("Group", "oidc:tenantry:tenant-users", "ClusterRole", "tenantry:namespace-creator")}; \
		assert all(b[:2] == ("ServiceAccount", "tenantry-operator") or b in native_bindings for b in bound), "unexpected role binding for a non-operator subject"; \
		token = [d for d in docs if d["kind"] == "Role"]; \
		assert [d["rules"] for d in token] == [[{"apiGroups": [""], "resources": ["serviceaccounts/token"], "resourceNames": ["tenantry-proxy-probe"], "verbs": ["create"]}]], "the only Role creates the probe token"'
	@# GOMEMLIMIT: 90 % of the memory limit, refused unless whole Mi or Gi.
	@helm template tenantry-operator $(OPERATOR_CHART) | grep -qx '              value: 1843MiB' || { echo "GOMEMLIMIT is not 1843MiB for 2Gi"; exit 1; }
	@helm template tenantry-operator $(OPERATOR_CHART) --set resources.limits.memory=512Mi | grep -qx '              value: 460MiB' || { echo "GOMEMLIMIT is not 460MiB for 512Mi"; exit 1; }
	@for m in 1.5Gi 2G 2048; do ! helm template tenantry-operator $(OPERATOR_CHART) --set resources.limits.memory=$$m >/dev/null 2>&1 || { echo "memory limit $$m rendered a GOMEMLIMIT"; exit 1; }; done
	@diff -r $(OPERATOR)/config/crd/bases $(OPERATOR_CHART)/files/crds && diff $(OPERATOR)/config/rbac/role.yaml $(OPERATOR_CHART)/files/role.yaml || { echo "chart is behind operator/config: run make operator-generate"; exit 1; }

.PHONY: operator-isolation
operator-isolation: ## Cluster side of the isolation suite (PRODUCT-PLAN §24.4) against KUBE_CONTEXT; creates and deletes optest-iso-* Workspaces
	cd $(OPERATOR) && KUBE_CONTEXT=$(KUBE_CONTEXT) go test -tags lab -count=1 -v -timeout 20m ./test/isolation

.PHONY: e2e-personas
e2e-personas: ## Persona scenario of PRODUCT-PLAN §24.3 on the lab (KUBE_CONTEXT), with throwaway optest-* accounts; needs kubectl and helm
	cd test/e2e && GOWORK=off E2E_KUBE_CONTEXT=$(KUBE_CONTEXT) go test -count=1 -v -timeout 60m ./...

.PHONY: run-operator deploy-operator
KUBE_CONTEXT ?= hocbt@kubernetes
run-operator: ## Run the operator locally against KUBE_CONTEXT, with your kubeconfig's rights (stop the in-cluster one first)
	cd $(OPERATOR) && go run ./cmd/manager --context=$(KUBE_CONTEXT) \
		--service-account=system:serviceaccount:tenantry-operator:tenantry-operator --webhook-port=0 --zap-devel
deploy-operator: ## Build and load the operator and proxy images, then install or upgrade the chart on the lab (values in deploy/cluster/values)
	deploy/cluster/deploy-operator.sh
