# Show a failed test's journey on the pull request

When a test fails in CI, the `kubetape-report` action asks the hub what
happened across services and puts a short summary on the job and on the pull
request: every hop with its status code, the first failing hop, and
optionally a replay of the journey with a diff against the recording.

It is bash, curl and jq. It never fails the job itself, so it cannot hide the
test failure it reports on.

## Use it

Tag every test request with a unique id in the header the hub groups by
(`X-Test-Id` by default), make the hub reachable from the runner, and run the
action when the tests fail:

```yaml
jobs:
  e2e:
    runs-on: ubuntu-latest
    permissions:
      contents: read
      pull-requests: write   # lets the action post its comment
    steps:
      - uses: actions/checkout@v4
      # ... create the cluster, install kubetape, deploy your app ...
      - name: run tests
        run: ./run-tests.sh   # writes the ids of failed tests to failed-ids.txt
      - name: port-forward the hub
        if: failure()
        run: |
          kubectl -n kubetape port-forward svc/kubetape-tox 8080:8080 &
          sleep 3
      - name: explain the failure
        if: failure()
        uses: ramdevcm/kubetape/.github/actions/kubetape-report@v0
        with:
          hub-url: http://localhost:8080
          test-ids: ${{ steps.tests.outputs.failed }}   # or: $(cat failed-ids.txt)
          replay-target: http://my-app.staging.svc.cluster.local:8080
```

## Inputs

| Input | Default | Meaning |
|---|---|---|
| `hub-url` | required | Hub base URL reachable from the runner |
| `test-ids` | required | Journey header values, separated by commas, spaces or newlines |
| `replay-target` | empty | Base URL to replay against; empty means no replay |
| `hub-user`, `hub-password` | empty | Basic auth, if the hub has it |
| `wait-seconds` | 30 | How long to wait for the hub to have the journey |
| `replay-timeout` | 120 | How long to wait for the replay |
| `comment` | true | Post or update one pull request comment |
| `pr-number` | from the event | Pull request to comment on |
| `github-token` | `github.token` | Token for the comment |

The action writes the report to the job summary, and its path is the `report`
output.

## Notes

- One comment per pull request: later runs update it in place.
- Pull requests from forks get a read-only token, so the comment is skipped
  with a warning. The job summary is still written.
- The replay runs from the hub, so `replay-target` must be reachable from the
  hub pod, not from the runner.
- If the hub has no journey for an id, the report says so. The usual cause is
  a test that did not send the header, or a hub that groups by another header.
