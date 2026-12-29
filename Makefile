SHELL := /bin/bash # Use bash syntax

AWS_SERVICE=$(shell echo $(SERVICE) | tr '[:upper:]' '[:lower:]')

.PHONY: gen-all
gen-all: prow-gen

# Assumes python3 is installed as default python on the host.
prow-gen: ## Compiles the Prow jobs
	@go run ./prow/jobs/generator.go
	@echo "Success! Templates for ProwJobs, Plugins, and Agent Workflows re-generated."

unit-test-tools: ## Run Go unit tests for ack-build-tools
	@go test ./prow/jobs/tools/... -count=1

leak-sweeper-coverage: ## Check the leak sweeper includes and kind mapping against the pinned aws-nuke resource types
	@go test ./prow/jobs/tools/cmd/command/leaksweeper -run 'TestCoverage|TestIncludes|TestNever|TestTier1' -count=1

leak-sweeper-update-types: ## Regenerate the pinned aws-nuke type list; needs the pinned aws-nuke on PATH
	@aws-nuke resource-types | grep -v '^ *>' | awk '{print $$1}' | LC_ALL=C sort > prow/jobs/tools/cmd/command/leaksweeper/testdata/resource-types-v3.69.1.txt

kind-test: ## Run functional tests for SERVICE
	@AWS_SERVICE=$(AWS_SERVICE) ./scripts/run-e2e-tests.sh

kind-helm-test: ## Run the Helm tests for SERVICE
	@AWS_SERVICE=$(AWS_SERVICE) ./scripts/run-helm-tests.sh

kind-ack-e2e-test: ## Run the ack CLI cluster e2e suite against a released SERVICE controller
	@AWS_SERVICE=$(AWS_SERVICE) ./scripts/run-ack-e2e-tests.sh

test-recommended-policy:
	@AWS_SERVICE=$(AWS_SERVICE) source ./scripts/iam-policy-test-runner.sh && assert_iam_policies

test-metadata-file:
	@AWS_SERVICE=$(AWS_SERVICE) source ./scripts/metadata-file-test-runner.sh && assert_metadata_file

delete-all-kind-clusters:	## Delete all local kind clusters
	@kind delete clusters --all
	@rm -rf build/*

help:           ## Show this help.
	@grep -F -h "##" $(MAKEFILE_LIST) | grep -F -v grep | sed -e 's/\\$$//' \
		| awk -F'[:#]' '{print $$1 = sprintf("%-30s", $$1), $$4}'
