    triage:
        description: "ACK Autopilot triage, mode api: one needs-config work item to one closed-enum decision (no tools, no GitHub token)"
        # Started only by the ACK Autopilot Dispatcher. agent-plugin
        # refuses `/agent triage` (dispatcher_only): its pods get the
        # agent-secrets volume and workflow-runner's role, and would skip the
        # Dispatcher's triage caps.
        image: {{printf "%s:%s" $.ImageContext.ImageRepo (index $.ImageContext.Images "add-resource") }}
        command: ["/app/triage-job.sh"]
        required_args: ["service", "resource", "field", "finding-class", "detector-work", "change-class", "sdk-to", "work-item"]
        optional_args: ["model", "server-default"]
        environment:
            GITHUB_ORG: ${TEST_INFRA_ORG}
        dispatcher_only: true
        timeout: "30m"
        resources:
            cpu: "1"
            memory: "2Gi"