# First-release checklist

No step in this checklist authorizes a release from an unreviewed working tree.

- [ ] Confirm every source file is committed and the release commit is reviewed.
- [ ] Confirm the version tag matches `vMAJOR.MINOR.PATCH` and points to the
      intended commit without moving an existing tag.
- [ ] Run `make bootstrap generate check-generated build test lint vulncheck
      ui-build ui-test helm-test`.
- [ ] Run `go test -race ./... -count=1`, `make docker-integration`, and
      `make release-smoke`.
- [ ] Re-run `make agentsandbox-integration` against the pinned Agent Sandbox
      controller when the release claims that provider.
- [ ] Run `make release-check`, `make release-snapshot`, and
      `make release-docker-validate`; inspect all archives and image platforms.
- [ ] Confirm `git diff --check` and a clean working tree.
- [ ] Review dependency, secret, vulnerability, and generated-code CI results.
- [ ] Set `appVersion` in `deploy/helm/meridian/Chart.yaml` to the release
      version, and bump the chart `version` when the chart changed.
- [ ] Review `CHANGELOG.md`, upgrade/rollback notes, migration compatibility,
      SBOM generation, and known limitations.
- [ ] Verify Docker base digests, action commit pins, GoReleaser, Syft, Cosign,
      Go, Bun, Agent Sandbox, and Helm versions against their upstream sources.
- [ ] Confirm release workflow permissions are limited to the tag-only release
      job and no pull-request job receives signing or package-write authority.
- [ ] Inspect the draft GitHub release, archives, checksums, SPDX SBOMs,
      provenance attestations, Sigstore bundles, and multi-architecture manifests.
- [ ] Independently verify at least one archive, the daemon and thin Capsule
      images, and each official harness pack image using the exact commands
      in `docs/operations.md`.
- [ ] Exercise install, upgrade from every migration boundary, backup, restore,
      cleanup, and uninstall on disposable infrastructure.
- [ ] Confirm hosted hostile multi-tenancy remains explicitly unsupported
      pending external security review and a validated hardened runtime.
- [ ] Wait for the `release` workflow to finish. On a stable tag it publishes
      the draft as the latest release only after every job succeeds, including
      the desktop jobs and "Publish desktop update manifest and checksums",
      and only when the tag matches the chart `appVersion` and the changelog
      section. It then updates the Homebrew tap. A prerelease tag stays a
      draft. If a run leaves the release unpublished, publish that draft with
      `gh release edit vX.Y.Z --draft=false --latest` only after those jobs
      and the version gates have been checked. Do not sign, tag, or publish
      from a developer workstation.
- [ ] Confirm the release includes the universal macOS desktop disk
      image, the app zip, the amd64 Linux `.deb`, their SPDX SBOMs, and
      Sigstore bundles, `install-desktop.sh` and
      `install-desktop.sh.sigstore.json`, `latest.json` with
      `darwin-aarch64`, `darwin-x86_64`, and `linux-x86_64` entries, and that
      `checksums.txt` lists the archives, the manifest, and
      `install-desktop.sh`.
- [ ] Verify the attached `install-desktop.sh` with `cosign verify-blob` and
      `gh attestation verify` as for an archive in `docs/operations.md`.
- [ ] Confirm the `homebrew` workflow committed `Formula/meridian.rb` and
      `Casks/meridian-desktop.rb` for the tag to `OrlojHQ/homebrew-tap`, then
      `brew upgrade meridian`, `brew test meridian`, and
      `brew install --cask orlojhq/tap/meridian-desktop` on a disposable Mac.
