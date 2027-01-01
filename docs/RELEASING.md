# Releasing swbctl

A release is a tag `vX.Y.Z` with these assets, built and signed by `.github/workflows/release.yml`:

| Asset | What |
|---|---|
| `swbctl-linux-amd64`, `swbctl-linux-arm64` | the binary (static, `CGO_ENABLED=0 -trimpath`) |
| `swbctl-darwin-arm64` | the same for a Mac: a machine's agent, which runs the `linux-arm64` one in Docker's VM. Not signed by Apple: it is downloaded with `curl`, which Gatekeeper doesn't check |
| `manifest.json` | `version`, `commit`, the levels (`api`, `api_min`, `protocol`, `setup_schema`, from `docs/site/reference/compat.json`) and every other asset's SHA-256 and size |
| `manifest.json.sig` | one line: the base64 of the Ed25519 signature of `manifest.json` |
| `checksums.txt` | for `sha256sum -c` (a convenience: the signed manifest is what counts) |
| `contract-fixtures.tar.gz` | `compat.json`, the setup protocol goldens, `diff-lines.json` and the canvas pages the server builds (`server-canvas.html`, `readme-canvas-v2.html`), for the app's tests |

## Versions

SemVer, independent of the app's and Android's. `scripts/version.sh` prints a build's version:

- a clean checkout of a release tag: `1.0.0` (`1.0.0-rc.1` at an rc tag);
- anything else: `1.0.1-dev.<commits since v1.0.0>+g<7-char sha>[.dirty]` (`.dirty`: uncommitted changes or untracked files git doesn't ignore); after a release candidate, `1.0.0-rc.1.dev.<n>+g<sha>`. Both sort after the tag they count from and before the next release, which `swbctl version --compare` and the app's update offer rely on.

It fails without git history or a `vX.Y.Z` tag (no guessing). A build without history sets `SB_VERSION`, which must be SemVer. The tags start at `v0.1.0`, put on the import commit as the baseline; no release is built for it.

`scripts/next-version.sh` works out the next version from the commit subjects since the last final tag (`-rc.N` tags don't count):

| Commits since the last release | Before 1.0 | From 1.0 |
|---|---|---|
| any breaking change: `type!:` or a `BREAKING CHANGE:` footer | minor | major |
| `feat` | minor | minor |
| `fix`, `perf`, `refactor`, any other prefix (`core:`, `desktop:`) or none | patch | patch |
| only `docs`, `test`, `style`, `chore`, `ci` | nothing to release | nothing to release |

Merge commits don't count; the commits they bring in do. The release notes list the counted commits under Breaking, Features, Fixes (`fix`, `perf`) and Other (`refactor`, any other prefix, none). Each `@` and `#` in a subject is followed by an invisible zero-width space (`&#8203;`), so a subject's `@name` notifies nobody and `#123` links no issue.

## Cutting a release

1. Run CI on `main` by hand first, and wait for it to go green (CI runs on pull requests, not on pushes, so `main` has no standing result):
   ```sh
   gh workflow run ci.yml -R Sh1d0w/switchboard-core --ref main
   gh run watch -R Sh1d0w/switchboard-core
   ```
2. On GitHub, open **Actions → Release → Run workflow**, keep the branch on **main**, then pick:
   - **bump:** `auto` (the table above), or force `patch`, `minor` or `major`. `major` before 1.0 gives `1.0.0`, which is the public launch.
   - **prerelease:** a release candidate `X.Y.Z-rc.N`, marked pre-release and never "latest".
3. Click **Run workflow**. From a terminal, the same run is:
   ```sh
   gh workflow run release.yml -R Sh1d0w/switchboard-core --ref main -f bump=auto -f prerelease=false
   gh run watch -R Sh1d0w/switchboard-core
   ```

The run plans, then calls `ci.yml` (tests at that exact commit), builds the three binaries, signs, creates a **draft** release, uploads the assets, downloads them back and checks them, and publishes. Publishing creates the tag at the planned commit, so a failed run leaves no tag behind. The run's summary shows the version and the notes. "Nothing to release" ends the run green.

**The first release, v1.0.0.** `auto` counts from `v0.1.0` and would give `0.2.0` (or `0.1.1` for fixes only), so the first release runs with **bump: major** both times (the plan job refuses any 0.x version): `v1.0.0-rc.1` first (prerelease on), tested by hand, then a run from the same commit with prerelease off, which gives `v1.0.0`. From then on `auto` is right, and a breaking change (`!` or `BREAKING CHANGE:`) makes a major release.

**After a release:** the app pins it with `bin/bump-swbctl <version>` in the app repo, in a commit of its own.

## The signing key

Plain Ed25519. The private key (PEM, PKCS#8) is the repository secret `SB_RELEASE_KEY`. Only the "Sign" step of `release.yml` reads it, through `swbctl release sign`, which also takes the key as the base64 of its raw 32-byte seed, never prints it, and refuses a key the binary doesn't trust. The public key is `docs/release.pub` (PEM), and `internal/release/keys.go` holds it as raw base64.

**The keys** were generated on 2026-12-09: current `c738f503108f64c7` (the secret) and next `3ecb92167769dfe8` (offline). Before that, `keys.go` held a marked placeholder: a swbctl built with only the placeholder trusts no key, so it fails closed (`release verify`, `release fetch`, `self-update` and `server update` refuse with "this swbctl has no release key built in", a release-build server refuses every update, and the release job stops at its build step with "swbctl trusts no release key").

`swbctl version --json` lists the keys a build knows, each with its **id** (the first 16 hex characters of the SHA-256 of the raw 32-byte public key, as printed below) and its status. The status decides what the key may do:

| Status | Verifies | Signs (`release sign`) |
|---|---|---|
| `current` | any release | yes |
| `next` | any release | no (until a later build lists it as `current`) |
| `retired` | releases up to its `max_version` only | no |
| `test` (a dry-run build only, below) | any release | yes |

There are two keys from the first release on. **Current** signs, and is in the secret. **Next** is kept offline only. Its public key is listed in `keys.go`, and every copy in the field accepts a release it signed, so the key can take over in one release, when the current one is rotated out or leaks, with nothing to do by hand. It signs nothing until then: `release sign` refuses it, and `release.yml` checks the signing key is the current one. **Accepted risk:** whoever steals the offline next key can sign releases that every copy accepts; that is why it stays offline (encrypted storage, never in a secret or a session), and it exists for exactly this. A retired key carries the highest version it signed (`{"retired", "<key>", "0.4.2"}`): a release above that signed with it is refused, so a retired key that leaks later can't vouch for anything new.

The repository is public now. The key is still a plain repository secret, and that is weaker than it looks. `release.yml`'s checks (manual dispatch, `main` only, the key in one step) prevent accidents, not abuse. Any workflow run on any branch can read a repository secret, so anyone, or any agent, who can push a branch here could read the key with a workflow of their own. Keep write access to this repo to yourself. The key should move into an environment `release` with a required reviewer and `main` as its only branch, which public repositories can have; until that is done, it is a repository secret as described here.

### Generating the keys (once, on your own computer)

Run this yourself, on your own computer. Neither key file goes into the repo, a chat, a scratch folder or a Claude session. Use a folder on storage you keep offline: an encrypted USB stick, or move the files into your password manager afterwards.

```sh
cd /run/media/$USER/<your-usb>/switchboard-release   # an offline place of your choice
umask 077                                             # key files readable by you only
openssl genpkey -algorithm ed25519 -out release-key-1.pem   # current
openssl genpkey -algorithm ed25519 -out release-key-2.pem   # next (stays offline)
openssl pkey -in release-key-1.pem -pubout -out release-1.pub
openssl pkey -in release-key-2.pem -pubout -out release-2.pub

# the secret: piped from the file, so the key never appears in your shell history or argv
gh secret set SB_RELEASE_KEY -R Sh1d0w/switchboard-core < release-key-1.pem

# public keys for the repo: docs/release.pub, and the raw form + id for internal/release/keys.go
REPO=~/src/switchboard-core   # your checkout
cp release-1.pub "$REPO/docs/release.pub"
# (the raw key is the last 32 bytes of the DER; the id is the start of its SHA-256)
for k in release-1.pub release-2.pub; do
  echo "$k key: $(openssl pkey -pubin -in "$k" -outform DER | tail -c 32 | base64)"
  echo "$k id:  $(openssl pkey -pubin -in "$k" -outform DER | tail -c 32 | sha256sum | cut -c1-16)"
done
```

Commit `docs/release.pub`, and replace the placeholder line in `internal/release/keys.go` with the two raw keys:

```go
var releaseKeys = []struct{ status, raw, max string }{
	{"current", "<release-1.pub key>", ""}, // id <release-1.pub id>
	{"next", "<release-2.pub key>", ""},    // id <release-2.pub id>
}
```

Then `go test ./internal/release` checks they parse, and `swbctl version --json` shows both ids. These commands were checked on OpenSSL 4.1.1 with a throwaway key: Go's `x509.ParsePKCS8PrivateKey` and `x509.ParsePKIXPublicKey` read the same files, and openssl and Go verify each other's signatures.

### Verifying a release by hand

Use a `docs/release.pub` you trust: the one in your own checkout, at a commit you have reviewed. A copy downloaded beside the release is no proof.

```sh
V=1.0.0 REPO=~/src/switchboard-core   # your reviewed checkout
mkdir -p ~/swb-$V && cd ~/swb-$V
for f in swbctl-linux-amd64 manifest.json manifest.json.sig; do
  curl -fLO "https://github.com/Sh1d0w/switchboard-core/releases/download/v$V/$f"
done
base64 -d manifest.json.sig > sig.bin
openssl pkeyutl -verify -pubin -inkey "$REPO/docs/release.pub" -rawin -in manifest.json -sigfile sig.bin
#   → Signature Verified Successfully
sha256sum swbctl-linux-amd64; jq -r '.assets["swbctl-linux-amd64"].sha256' manifest.json   # the same hash twice
jq -r .version manifest.json                                                               # → 1.0.0
```

`swbctl release verify --all manifest.json` does the same with the keys built into swbctl, and checks every file beside it against the manifest. `swbctl release verify swbctl-linux-amd64` checks one file against the `manifest.json` beside it.

### Rotating the key

Every copy in the field already accepts the next key (key 2), so it takes over in one release.

**Planned rotation** (yearly, or when someone with access to the repo leaves):
1. Generate key 3 offline, as above.
2. **Release R:** `keys.go` gets key 2 `current`, key 1 `{"retired", "<key 1>", "<the last release key 1 signed>"}` (it still verifies those, so `release fetch --version <old>` keeps working) and key 3 `next`. `docs/release.pub` becomes key 2's public key. `gh secret set SB_RELEASE_KEY < release-key-2.pem`, then release: R's own binary signs with key 2, its current key, and every copy in the field accepts R because key 2 is their next key.
3. Update what you run to R (servers with `swbctl server update`, their machines follow; your own swbctl with `swbctl self-update`; the app's pin).
4. Keep key 1 offline until no supported version needs it, then destroy it.

A copy older than the first release that listed key 2 (as next or current) can't take R: update it by hand, as below.

**The key leaked** (key 1, the current one):
1. `gh secret delete SB_RELEASE_KEY` at once: a release then fails closed at "Sign".
2. `keys.go`: drop key 1 entirely (never retire a leaked key), make key 2 `current` and a new key 3 `next`; `docs/release.pub` becomes key 2's; `gh secret set SB_RELEASE_KEY < release-key-2.pem`. Release a patch P at once and update the app's pin. P is signed with key 2, which every copy in the field accepts already (their next key). The app itself was safe either way: it pins swbctl by SHA-256 (`swbctl.lock`), not by signature.
3. **Update everything to P now**: `swbctl server update --to P` on each server (its machines follow), `swbctl self-update` on your computers. Until a copy runs P it still accepts key 1, so whoever holds key 1 and can reach it could hand it a release of their own. From P on, key 1 verifies nothing, and a server refuses any release older than itself ([Signed updates](#signed-updates-and-the-version-floor)), so nobody can move it back to a build that trusts key 1.
4. **By hand**, only for a copy older than the first release that listed key 2: download P's `swbctl-linux-<arch>`, `manifest.json` and `manifest.json.sig`; check them with openssl against the new `docs/release.pub` ("Verifying a release by hand"); `install -m 755 swbctl-linux-<arch> ~/.local/bin/swbctl`; put the release's signature beside it, written by P's own binary (`XDG_CACHE_HOME=$PWD/c ./swbctl-linux-<arch> release fetch --from <that dir> --version P`, then copy `c/switchboard/releases/P/swbctl.sig` to `~/.local/bin/swbctl.sig`); then `systemctl --user restart switchboard` (a server) or `switchboard-machine` (a machine), or set the machine up again. A release machine on such an old build refuses P's binary from its server (it logs `not taking the control plane's binary: … doesn't verify`) and is offline until it is updated this way.

**The next key leaked** (key 2, the offline one): it can sign releases every copy accepts. Make key 3 the new `next` in `keys.go`, drop key 2, and release with key 1 (still current); update everything to it at once, as in step 3.

## Signed updates and the version floor

What checks a release, and against what (code: `internal/release/verify.go`):

- **A server** (`PUT /server/update/swbctl` and `swbctl.sig`, then `POST /server/update`): a development build (`dev`, or a version with a `dev` pre-release identifier) takes any upload. Every other server takes only the release's binary for its CPU, by a signature its keys accept for that version, **and never a release older than itself**. Without the floor, an Owner device could move a server back to a signed release that still trusts a key revoked since. Going back is by hand on the server's computer (`swbctl.prev` or `swbctl.old`: docs/site/how-to/update.md, "Going back").
- **A machine** (`GET /machine/v1/binary` and `binary.sig`): a machine that isn't a development build runs its control plane's binary only with the release's signature, which the server keeps beside its own binary (`swbctl.sig`) and serves. A machine on another CPU is served that CPU's binary of the same release, which the server downloads from GitHub: so a release must stay published with both binaries. No floor: the machine follows its control plane's build exactly. So a release server needs its `swbctl.sig`: `swbctl server update` and `swbctl self-update` keep it; anything else that installs a release on a server must too.
- **Downloads** (`release fetch`, `self-update`, `server update`): always checked, whatever the build.

## A run failed

Re-running is safe. "Re-run all jobs" and "Re-run failed jobs" both build the same commit, and nothing is tagged until the last step.

| Where | What to do |
|---|---|
| **Plan**: "Run Release from main" | Start it from `main`. |
| **Plan**: shallow clone, or a tag that isn't `vX.Y.Z` | Fix or delete that tag (`git push --delete origin <tag>`). |
| **Test** | A real failure at that commit. Fix it on `main` and start a new run. Don't re-run, because a re-run tests the same commit. |
| **Build** | Re-run. If `version --json` disagrees with `compat.json`, the code and `compat.json` are out of step: fix that on `main`. |
| **Sign**: `SB_RELEASE_KEY is not set` | Set the secret (above), then re-run failed jobs. |
| **Build**: "swbctl trusts no release key" | `internal/release/keys.go` still holds the placeholder: generate the keys and commit them (above). |
| **Sign**: "isn't one this swbctl trusts" | The secret and `keys.go` hold different keys. Fix whichever is wrong, then start a new run (the binary carries `keys.go`). |
| **Verify**: openssl says the signature doesn't verify | The secret and `docs/release.pub` are different keys. Fix whichever is wrong, then re-run. |
| **Draft / upload / verify the draft** | Re-run failed jobs. The draft is found and reused, and its assets are overwritten (`--clobber`). |
| **Publish**: the tag points at another commit | Something tagged by hand in between. Delete the release and the tag, then start a new run. |
| "The tag exists without a release" | Someone pushed the tag by hand. If it's at the right commit, delete it (`git push --delete origin vX.Y.Z`) and re-run. The run creates it again. |
| A stale draft for a version no longer planned | `gh release delete vX.Y.Z -R Sh1d0w/switchboard-core --yes`. A draft has no tag, so nothing else changes. |

**A bad published release:** never reuse its version. Fix it on `main` and release the next patch. Delete the bad release and its tag only if no app has pinned it yet (check `swbctl.lock` in the app repo). If you turn on GitHub's immutable releases for this repo, the draft → upload → publish order already fits it: assets are only ever changed while the release is a draft.

## A dry run, on your own computer

The release steps can be run end to end without GitHub and without the real key, with a throwaway key that is created and deleted in a temporary folder. This is how the release steps were checked before the first release. Two settings exist for it only:

- `-ldflags "-X <module>/internal/release.testKey=<raw public key, base64>"` builds a swbctl that also trusts that key, listed as `"status": "test"` in `version --json`. `-X <module>/internal/release.testNextKey=<base64>` adds one of status `next`, to rehearse a release signed with the next key. Both are marked `"dry_run": true` there, and `release.yml` refuses a binary that lists either.
- `SB_RELEASE_TEST_URL=http://127.0.0.1:PORT` makes `release fetch`, `self-update` and `server update` download from a local server instead of GitHub. That server must use GitHub's public release paths: `/<owner>/<repo>/releases/download/v<V>/<file>` and `/<owner>/<repo>/releases/latest/download/<file>` (either may redirect). It must be on this computer (`127.0.0.1`, `::1` or `localhost`; anything else is refused), may answer over plain http, and swbctl says on stderr that a test setting is in use. Nothing sends a token to it or to GitHub. Signatures are checked as always.

```sh
REPO=~/src/switchboard-core   # your checkout
T=$(mktemp -d) && cd "$T" && umask 077
openssl genpkey -algorithm ed25519 -out test-key.pem
pub=$(openssl pkey -in test-key.pem -pubout -outform DER | tail -c 32 | base64)
m=$(cd "$REPO" && go list -m)
for a in amd64 arm64; do
  (cd "$REPO" && CGO_ENABLED=0 GOOS=linux GOARCH=$a go build -trimpath \
    -ldflags "-w -X $m/internal/core.Build=0.9.0 -X $m/internal/release.testKey=$pub" -o "$T/swbctl-linux-$a" ./cmd/swbctl)
done
# manifest.json and checksums.txt: the release job's "manifest.json and checksums.txt" step, run in $T
SB_RELEASE_KEY="$(cat test-key.pem)" ./swbctl-linux-amd64 release sign manifest.json > manifest.json.sig
./swbctl-linux-amd64 release verify --all manifest.json
openssl pkey -in test-key.pem -pubout -out test.pub
base64 -d manifest.json.sig > sig.bin && openssl pkeyutl -verify -pubin -inkey test.pub -rawin -in manifest.json -sigfile sig.bin
cd / && rm -r "$T"   # the throwaway key goes with it
```

Point `XDG_CACHE_HOME` at a temporary folder too, so test releases never land in your real release cache, and `SB_ADDR` at a scratch server, never yours.

## Since the repo went public

The repository is public since 2026-12-09, so its releases download without a token or sign-in. What going public asked for, and what is still open:

- Run gitleaks over the whole repo: `ci.yml`'s "Secret scan" job runs it on every CI run (a pull request's own commits; every branch by hand and in a release), with the known fake test secrets in `.gitleaksignore`. Run a privacy grep for the tailnet name, the servers' IPs and home paths: `git grep -nE '\.ts\.net|([0-9]{1,3}\.){3}[0-9]{1,3}|/home/[a-z]|/root/'`. Findings are fixed, or the user decides.
- Move `SB_RELEASE_KEY` into an environment `release` with a required reviewer ("The signing key", above), and add `actions/attest-build-provenance` to the release job.
