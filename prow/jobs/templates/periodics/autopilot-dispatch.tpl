- name: autopilot-dispatch
  decorate: true
  # The Dispatcher tick (30 minutes). Ingests the issues
  # detect-api-changes files at 08:00 and 20:00 within half an hour. Safe to
  # re-run by hand: a tick with nothing new changes nothing.
  cron: "*/30 * * * *"
  # The ledger has one writer at a time.
  max_concurrency: 1
  decoration_config:
    # Below the 30-minute tick (timeout ladder).
    timeout: 20m
    grace_period: 5m
  annotations:
    description: ACK Autopilot Dispatcher tick. Ingests detect-api-changes issues into ack-private/autopilot, routes and caps work items, and logs the launches it would make (shadow launcher)
    karpenter.sh/do-not-disrupt: "true"
  extra_refs:
  - org: ${TEST_INFRA_ORG}
    repo: ${TEST_INFRA_REPO}
    base_ref: ${TEST_INFRA_BRANCH}
    workdir: true
    path_alias: github.com/aws-controllers-k8s/test-infra
  labels:
    preset-github-secrets: "true"
  agent: kubernetes
  spec:
    # Becomes autopilot-dispatcher (prow/autopilot/deploy/) in
    # SECURITY-REVIEW.md "Going live", before the ledger token and the real
    # launcher: periodic-service-account can neither read that token nor
    # create ProwJobs.
    serviceAccountName: periodic-service-account
    containers:
      - image: {{printf "%s:%s" $.ImageContext.ImageRepo (index $.ImageContext.Images "detect-api-changes") }}
        resources:
          limits:
            cpu: 1
            memory: "1Gi"
          requests:
            cpu: 1
            memory: "1Gi"
        env:
          # "true" commits and pushes the ledger; anything else is a dry run.
          # Write mode refuses to run unless AUTOPILOT_LEDGER_TOKEN is set and
          # is not the shared GITHUB_TOKEN. Do not set to true until the secret
          # exists and ack-private/autopilot/ (workitems/ and policy/) has been
          # bootstrapped.
          - name: AUTOPILOT_LEDGER_WRITE
            value: "false"
          # The ledger token (for now a classic ack-bot PAT, scope repo, apart
          # from the shared ack-bot token; later the GitHub user ack-autopilot's),
          # used for every git and GitHub call in write mode. Synced
          # from Secrets Manager ack/prow/autopilot-ledger-token by the
          # autopilot-ledger-token SecretProviderClass
          # (prow/autopilot/deploy/secret-provider.yaml) once the ledger-token
          # volume below is mounted. Optional, so the dry run starts before
          # the secret exists.
          - name: AUTOPILOT_LEDGER_TOKEN
            valueFrom:
              secretKeyRef:
                name: autopilot-ledger-github-token
                key: token
                optional: true
          # "true" posts status comments on the api-change issues; needs ledger
          # writes, and Issues: write on the ledger token.
          - name: AUTOPILOT_COMMENT
            value: "false"
          # "true" lets policy/autopilot.yaml `launcher: prow` create ProwJobs
          # (the real launcher). Do not set until every item of
          # prow/autopilot/deploy/SECURITY-REVIEW.md "Going live" is done:
          # the org rulesets, the review, the manifests in that directory
          # applied, and serviceAccountName above set to autopilot-dispatcher.
          - name: AUTOPILOT_LAUNCHER_ENABLED
            value: "false"
          # "true" launches sdk-bump with AUTOPILOT_SDK_BUMP_WRITE=true (push
          # autopilot/<svc>/sdk-bump, open and edit the draft PR as ack-bot);
          # "false" makes every bump and refresh run a dry run. The lane's own
          # switch, apart from the launcher's: its pod builds untrusted code
          # with ack-bot's token, so keep it "false" until the sdk-bump "Going
          # live" items in prow/autopilot/deploy/SECURITY-REVIEW.md are done.
          - name: AUTOPILOT_SDK_BUMP_WRITE_ENABLED
            value: "false"
          # "true" lets the Dispatcher mark a gated draft PR ready for review
          # with AUTOPILOT_PR_GITHUB_TOKEN (a
          # controller-repo token, mounted the same way as GITHUB_TOKEN). Off:
          # gated drafts stay draft and a person marks them ready.
          - name: AUTOPILOT_PR_WRITE
            value: "false"
          # The base64 public half of the secret autopilot-dod-signing-key,
          # printed by "ack-build-tools autopilot dod-keygen".
          # It is not a secret. The Dispatcher trusts a dod verdict only with
          # a valid signature from that key; empty trusts none, and dod gates
          # wait until they escalate GATE_STALLED.
          - name: AUTOPILOT_DOD_PUBLIC_KEY
            value: ""
          # The logins the gate requires as PR authors: the
          # agent workflows open PRs as the owner of agent-github-pat-token,
          # sdk-bump as the owner of its token. A mismatch escalates
          # PR_AUTHOR_MISMATCH, so set them to the deployment's tokens.
          - name: AUTOPILOT_AGENT_AUTHOR
            value: "ack-agent"
          - name: AUTOPILOT_SDK_BUMP_AUTHOR
            value: "ack-bot"
          # The job's CloudWatch metrics (the list is
          # in metrics.go), published once per job from the script's exit
          # trap. Empty publishes nothing; the tick still prints them. The
          # shared periodic role has no CloudWatch grant (every
          # periodic and the sdk-bump pods share it, so any of them could
          # forge RunSucceeded): set "ACK/Autopilot" in the go-live step that
          # sets serviceAccountName to autopilot-dispatcher, whose role allows
          # this namespace only.
          - name: AUTOPILOT_METRICS_NAMESPACE
            value: ""
          - name: AUTOPILOT_METRICS_REGION
            value: "us-west-2"
          # The prow launcher resolves agent-workflows.yaml's image repository
          # with it, as the agent-workflow-config chart does for agent-plugin.
          - name: PROW_IMAGES_REPO_URI
            value: "${PROW_IMAGES_REPO_URI}"
        command: ["/bin/sh", "-ec"]
        args:
          - |
            go build -mod=mod -o /tmp/ack-build-tools ./prow/jobs/tools/cmd
            exec sh ./scripts/autopilot-dispatch.sh ${TEST_INFRA_ORG}
        volumeMounts:
          - name: github-token-censor
            mountPath: /etc/github-censor
            readOnly: true
          - name: ledger-token-censor
            mountPath: /etc/autopilot-ledger-censor
            readOnly: true
          # Uncomment with the volume below in the go-live step that creates
          # the token (SECURITY-REVIEW.md "Going live"), after
          # serviceAccountName is autopilot-dispatcher: a CSI mount cannot be
          # optional, and before then the class or the grant is missing and
          # the pod would not start.
          # - name: ledger-token
          #   mountPath: /etc/autopilot-ledger-token
          #   readOnly: true
    # Mounted only so the sidecar censors the tokens in logs (same as detect-api-changes).
    volumes:
      - name: github-token-censor
        secret:
          secretName: prowjob-github-pat-token
      - name: ledger-token-censor
        secret:
          secretName: autopilot-ledger-github-token
          optional: true
      # The Dispatcher-only class that syncs the ledger token (above).
      # - name: ledger-token
      #   csi:
      #     driver: secrets-store.csi.k8s.io
      #     readOnly: true
      #     volumeAttributes:
      #       secretProviderClass: autopilot-ledger-token
