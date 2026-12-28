# golden-paths

Three golden paths to copy: a web service, a Terraform module and a scheduled
job. Each one is a schema, a job and two profiles under `paths/`, with one
component that follows it.

| Path | Component | `verify` (staging) | `release` (production) adds |
|---|---|---|---|
| `web-service` | `services/orders` | test, build, smoke | package |
| `terraform-module` | `modules/private-bucket` | fmt, init, validate, test | package |
| `scheduled-job` | `jobs/nightly-report` | test, rerun, render | package |

The paths stop at a package. They deploy nothing and need no cloud account.

## Try it

You need `orun`, Node.js 20 or later, `curl`, and Terraform 1.7 or later for
the module. `terraform init` downloads the AWS provider, which is large.

```bash
cd examples/golden-paths
orun plan --view dag
orun plan --component orders --output plan.json
orun run plan.json
```

## Break it

| Change | What stops it |
|---|---|
| `port: "18080"`, as text, in `services/orders/component.yaml` | `orun plan` |
| `healthPath: /ready`, which the service does not serve | the `smoke` step |
| `block_public_policy = false` in `modules/private-bucket/main.tf` | the `test` step |
| Delete `modules/private-bucket/tests` | the `test` step |
| `schedule: "* * * * *"` in `jobs/nightly-report/component.yaml` | `orun plan` |
| `schedule: "15 99 * * *"`, an hour that does not exist, in the same file | `orun plan` |
| `appendFileSync` for `writeFileSync` in `jobs/nightly-report/job.js` | the `rerun` step |

The walkthrough is [Golden path examples](https://orun.dev/docs/learn/golden-path-examples/).
