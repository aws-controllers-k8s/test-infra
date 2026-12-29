- name: leak-sweeper
  decorate: true
  # UTC, Saturday. Test jobs are quietest at the weekend, and the tool also skips an
  # account while a job for one of its services is running.
  # No retry: Prow does not retry cron periodics, and the next run sweeps what a
  # failed run left. Re-running by hand is safe: dry-run changes nothing, and apply
  # re-scans first.
  cron: "0 8 * * 6"
  # One sweeper at a time: two runs would work on the same accounts.
  max_concurrency: 1
  # Backstop for a stalled run (default is 48h). It sits above the tool's own
  # --run-timeout (6h) so the tool stops and writes its summary first.
  # shortcut: sized without timings; re-size from the first dry-run durations.
  decoration_config:
    timeout: 7h
    grace_period: 10m
  annotations:
    description: Scans the service test AWS accounts for resources left behind by e2e tests, and (in apply mode, per service) deletes them. Runs in dry-run mode unless jobs_config.yaml says otherwise.
    # karpenter.sh/do-not-evict is deprecated: https://github.com/aws/karpenter-provider-aws/issues/5394
    karpenter.sh/do-not-disrupt: "true"
  extra_refs:
  - org: ${TEST_INFRA_ORG}
    repo: ${TEST_INFRA_REPO}
    base_ref: ${TEST_INFRA_BRANCH}
    workdir: true
    path_alias: github.com/aws-controllers-k8s/test-infra
  agent: kubernetes
  spec:
    serviceAccountName: sweeper-service-account
    containers:
      - image: {{printf "%s:%s" $.ImageContext.ImageRepo (index $.ImageContext.Images "leak-sweeper") }}
        # Up to --workers aws-nuke processes run at once.
        resources:
          limits:
            cpu: 2
            memory: "2Gi"
          requests:
            cpu: 2
            memory: "2Gi"
        env:
          # Deck's base URL, for the tool's check for running jobs.
          - name: PROW_URL
            value: https://prow.ack.aws.dev
        # --strict-exit: no alarm watches this job, so a failed account turns it red.
        command: ["ack-build-tools", "leak-sweeper",
          "--jobs-config-path", "./prow/jobs/jobs_config.yaml",
          "--mode", "{{ $.Config.LeakSweeper.Mode }}",
          {{- if $.Config.LeakSweeper.ApplyServices }}
          "--apply-services", "{{ range $i, $s := $.Config.LeakSweeper.ApplyServices }}{{ if $i }},{{ end }}{{ $s }}{{ end }}",
          {{- end }}
          "--max-remove-per-account", "{{ $.Config.LeakSweeper.MaxRemovePerAccount }}",
          "--blocklist-ssm-param", "/ack/prow/leak_sweeper/blocklist_accounts",
          "--run-timeout", "6h",
          "--round-timeout", "55m",
          "--max-rounds", "3",
          "--max-wait-retries", "600",
          "--workers", "4",
          "--strict-exit"]
