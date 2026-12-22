    fix-bug:
        description: "Fix one reported bug in an existing ACK resource"
        # Started by an /agent comment on the bug's issue in community or
        # ack-private. It shares the add-resource role-harness image.
        image: {{printf "%s:%s" $.ImageContext.ImageRepo (index $.ImageContext.Images "add-resource") }}
        command: ["/app/prow-job.sh"]
        required_args: ["service", "resource"]
        optional_args: ["model", "aws-sdk-version"]
        environment:
            GITHUB_ORG: ${TEST_INFRA_ORG}
            GITHUB_EMAIL_PREFIX: "327606448"
            GITHUB_ACTOR: ack-agent
        environmentFromSecrets:
            GITHUB_TOKEN:
                name: agent-github-pat-token
                key: token
        # The PR presubmit runs e2e, so the job skips it.
        e2e: false
        timeout: "5h"
        resources:
            cpu: "6"
            memory: "10Gi"
        extra_refs:
            - org: aws-controllers-k8s
              repo: code-generator
              base_ref: main
              env: CODEGEN_DIR
            - org: aws-controllers-k8s
              repo: runtime
              base_ref: main
            - org: aws-controllers-k8s
              repo: ack-dev-skills
              base_ref: main
              env: ACK_DEV_SKILLS_DIR
            - org: aws-controllers-k8s
              repo: test-infra
              base_ref: main
              env: TEST_INFRA_DIR
