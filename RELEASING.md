# Releasing

Versioning is SemVer. Before 1.0, minor bumps may break compatibility (called out in the changelog). The wire format in [CONTRACT.md](CONTRACT.md) is versioned with the project.

1. Move `Unreleased` entries in [CHANGELOG.md](CHANGELOG.md) under `## [X.Y.Z] - YYYY-MM-DD`.
2. Merge to `main` with green CI.
3. Tag and push: `git tag -s vX.Y.Z -m "vX.Y.Z" && git push origin vX.Y.Z`. Tags with a hyphen (`v0.2.0-rc.1`) publish as pre-releases.
4. The `Release` workflow then:
   - builds `ghcr.io/<org>/kubetape-tox` and `ghcr.io/<org>/kubetape-agent` for linux/amd64 + arm64 with SBOM and provenance attestations, signs them with cosign (keyless),
   - packages the Helm chart (`--version` and `--app-version` = tag) and pushes it to `oci://ghcr.io/<org>/charts/kubetape`,
   - creates the GitHub Release with the changelog section, the chart `.tgz`, SPDX SBOMs and `SHA256SUMS`.
5. Verify: `cosign verify ghcr.io/<org>/kubetape-tox:X.Y.Z --certificate-identity-regexp 'github.com/<org>/' --certificate-oidc-issuer https://token.actions.githubusercontent.com`.

The chart `version`/`appVersion` in `Chart.yaml` are placeholders; the release overrides them.
