# Agent instructions

Sub-agents working in this repo follow these rules:

- **Set up a test environment first.** Be proactive: build/run the app, seed it with mock data (or real data where available) and actually exercise the changes before considering them done.
- **Draft PR first, ready for review when verified.** Commit as you go. After your first commit, open a draft PR with `switchboard_open_pull_request` (`draft` true; unless the task explicitly says not to commit or push). When the work is verified, update the description and mark it ready for review with `switchboard_set_pull_request_state` (`state` "ready"). Never mark unverified work ready: leave it a draft and say why.
- **Verify before done.** Build, run and click through (or screenshot for visual changes, hit the endpoints for API changes) before marking the PR ready. For visual changes attach screenshots (`switchboard_attach`, and `upload_image` into the PR; with `gh`, the repeatable `--attach` flag).
- **Write it for the reviewer.** PR description: `## Summary`, `## Changes`, `## Testing` (one line per check you ran, with its result: ✅ passed, ❌ failed, ⚠️ not run and why), `## Screenshots` for visual changes, `## Notes` only when needed. Paste the PR link and the Testing list in the chat.

## Versions and the client API level

- **`"api"` in `GET /health` and `GET /whoami` is a public contract** (`core.APIVersion`, internal/core/version.go). Raise it only when a client must be updated to work with the server (an endpoint or field removed or renamed, semantics changed); additive changes don't need it. Raise it **together with Android's `SERVER_API`** (switchboard-android `core/.../model/ServerApi.kt`) in a matching Android PR: bumping only the server makes every Android install say "This app is older than the server". Document it in docs/site/reference/client-contract.md ("Health, whoami and versions"). It is not `core.ProtocolVersion` (control plane ↔ machines).
- **The desktop still compares r numbers on purpose** (`Backend::compareVersions`): it carries the server built from this repo, so the commit counts are comparable. Android's r counts its own repo, so Android compares `api`, never versions.
- **Build version** is `<VERSION>.r<commits>.g<7-char sha>[.dirty]` from `scripts/version.sh`. It fails without the full git history (`SB_VERSION` overrides it): don't add silent fallbacks. Stamp every Go build others run (`$(STAMP) $(GOBUILD)` in the Makefile); an unstamped `dev` build matches every build in `core.SameBuild`, so keep it to throwaway test binaries. Never commit built binaries.
