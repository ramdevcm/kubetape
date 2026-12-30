# Security Policy

## Reporting a vulnerability
Please **do not** open a public issue. Use GitHub's private vulnerability reporting: repository **Security → Report a vulnerability** (https://github.com/ramdevcm/kubetape/security/advisories/new). No email address is needed.

Include: affected version, component (agent, tox, ui, chart), reproduction steps, and impact. We acknowledge within 3 working days, give an assessment within 10, and aim to ship a fix within 90 days. We credit reporters unless asked not to, and ask for coordinated disclosure.

## Supported versions
Only the latest minor release receives security fixes until 1.0.

## Threat model notes (read before deploying)
- The agent runs with eBPF privileges on every node and observes plaintext socket data of all pods it can see. Restrict it with `agent.captureNamespaces` / exclude lists and `KUBETAPE_FORWARD=tagged`.
- Header values whose names match `token|secret|key|password|auth|cookie|credential|signature` are redacted on the node before leaving it. **Request and response bodies are not redacted.** Do not capture traffic carrying data you cannot store in the hub or ClickHouse.
- The hub has no authentication by default. Enable HTTP Basic Auth (`tox.auth`), and keep the service internal (ClusterIP or an internal ingress). Do not expose it to the internet.
- Replay sends real requests to in-cluster services. Use it only against environments where that is safe.
