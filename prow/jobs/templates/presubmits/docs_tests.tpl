  ${TEST_INFRA_ORG}/docs:
  - name: website-build
{{- if $.Config.PresubmitCluster }}
    cluster: {{ $.Config.PresubmitCluster }}
{{- end }}
    decorate: true
    optional: false
    run_if_changed: "^(website/|Makefile$)"
    annotations:
      # karpenter.sh/do-not-evict is deprecated: https://github.com/aws/karpenter-provider-aws/issues/5394
      karpenter.sh/do-not-disrupt: "true"
    spec:
      serviceAccountName: pre-submit-service-account
      containers:
      - image: {{printf "%s:%s" $.ImageContext.ImageRepo (index $.ImageContext.Images "deploy-docs") }}
        resources:
          limits:
            cpu: 2
            memory: "4Gi"
          requests:
            cpu: 1
            memory: "4Gi"
        command: ["make", "build"]
