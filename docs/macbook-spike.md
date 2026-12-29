# Spike: a MacBook M3 as a Switchboard machine

Pool machines are still Linux x86-64 only ([Add machines](site/how-to/add-machines.md)). This is
the checklist for trying one arm64 Linux VM on a MacBook before any support is built. **Nothing
here has run on a Mac yet**; that is what the spike is for.

| File | What it is |
|---|---|
| [`lima.yaml`](../scripts/macbook-spike/lima.yaml) | the VM: Debian 13 arm64 on Apple's Virtualization framework, with Lima's default outbound-only network |
| [`hand-install.sh`](../scripts/macbook-spike/hand-install.sh) | run inside the VM: Docker CE, Tailscale, the arm64 `swbctl`, the machine service |

The server and its installers stay as they are, and nothing changes on macOS but Lima.

## You, at the MacBook

### 1. Before you start

- [ ] `sw_vers -productVersion` says 15 or later. On an older macOS, add `--set '.nestedVirtualization=false'`
      to `limactl create` below, or the VM won't start.
- [ ] Pick the VM's memory. One chat may use up to 8 GB, and macOS needs its own share:

  | Mac | `--memory` | Chats at once, roughly |
  |---|---|---|
  | 16 GB | 8 | 1 |
  | 18 GB | 10 | 1–2 |
  | 24 GB | 14 | 2–3 |
  | 36 GB or more | 20 | 4 |

- [ ] 60 GB or more free on the Mac's disk. The VM's disk grows as it is used, up to 150 GB.

### 2. Create the VM

In the Mac's Terminal (Lima 2.3 or later). Set `MEM` to your number from the table. Before the pull
request is merged, set `REF` to its branch.

```sh
brew install lima
REF=main
MEM=8
BASE=https://raw.githubusercontent.com/Sh1d0w/switchboard-core/$REF/scripts/macbook-spike
curl -fsSLO "$BASE/lima.yaml" && curl -fsSLO "$BASE/hand-install.sh"
limactl create -y --name=switchboard --memory="$MEM" lima.yaml
limactl start switchboard
limactl copy hand-install.sh switchboard:hand-install.sh
```

- [ ] `limactl shell switchboard uname -m` says `aarch64`

### 3. Get a machine token

- [ ] In the app: **Settings → Machines → Add a machine**, name `macbook`, label `macbook`, then
      **Install it by hand**. Confirm it on another Owner device or with the bootstrap secret.
- [ ] Copy the **token** (`sbm_…`, shown once) and keep it until step 4 says **Done**.
      Leave the command beside it: that installer refuses arm64.

### 4. Run the hand install

Open a shell inside the VM:

```sh
limactl shell switchboard
```

Then, in that shell:

```sh
bash ~/hand-install.sh https://<server>.<tailnet>.ts.net
```

- [ ] Paste the token when asked (it isn't shown).
- [ ] Open the Tailscale link it prints and sign the VM in. If your tailnet uses device approval or
      Tailnet Lock, approve or sign the VM too; the script waits up to 30 minutes for each.
- [ ] It ends with **Done**, and the machine is online in **Settings → Machines**.
- [ ] Copy its last lines into the spike's notes: whether `/dev/kvm` is there, and whether
      Tailscale reaches the server directly or relayed (`via DERP`).

If it stops, it says why. Run it again once that's fixed: it skips what is done. It saves the token
only near the end, so an earlier stop means pasting it again.

### 5. Keep other work off it

As soon as it is online, any project without **Runs on** labels can start chats there.

- [ ] Set one test project's **Runs on** to `macbook`.
- [ ] Don't run more chats at once than the table says: the machine's capacity is only a preference,
      so nothing stops more from starting.
- [ ] Turn the machine's **Runs chats** off whenever you aren't testing.
- [ ] Don't use switchboard-android as the test project: its toolchain doesn't exist on arm64 Linux.

### 6. Lid test (once an agent has a chat running there)

Note the times, so they can be matched with the server's side. The server keeps a silent machine's
chats for 5 minutes.

- [ ] Close the lid for 2 minutes, open it. Is the machine online again, and the chat still going?
- [ ] The same for 10 minutes.
- [ ] Both again after `sudo pmset -a disablesleep 1`, on the power adapter. The setting is
      reported by a third party, not documented by Apple. Watch the heat, and undo it afterwards:
      `sudo pmset -a disablesleep 0`.

## An agent, once the machine is online

- [ ] Start a chat in the test project; time the base image build and the project's bootstrap
      image build. Record the first error if either fails.
- [ ] In that chat: `switchboard_graphic`, a motion render, a document conversion, the browser.
- [ ] Read the machine's CPU, memory, disk and storage in **Settings → Machines** during a build.
- [ ] During the lid test: when the machine goes offline and comes back, and what the chat shows.
- [ ] Write up what broke, and whether to go on with arm64 support or stop.

An agent can't do any of the steps at the MacBook, and can't reach the VM before it is a machine.

## Not known until it runs there

- **The VM itself:** Lima accepts the config, but no Mac has started it.
- **Relayed or direct:** behind the VM's NAT, Tailscale may relay its traffic, which would slow the
  first copy of the repositories. If it does, try Lima's `vzNAT` network next.
- **arm64 images:** the base image and this project's bootstrap script have branches for arm64 but
  have never been built on it. The machine builds both itself, on its first chat.
- **Android:** the bootstrap script skips the JDK, the Android SDK and Gradle on arm64, so there are
  no Android builds there. It also makes `gradle-seed-link` on x86-64 only: a start hook that calls
  it fails.
- **Docker for agents and Android devices** stay off there: both are x86-64 only in the code,
  whatever `/dev/kvm` says. The check is for later.
- **Sleep:** whether the VM's clock, Tailscale and the machine service recover after the lid opens.

## After a server update

The server can't update a machine with another kind of CPU. When the update changes the machine
protocol or the chat runner, the machine shows **update it by hand (swbctl setup machine)** and
runs no chats. Don't use that command, it refuses arm64. Run
`bash ~/hand-install.sh https://<server>.<tailnet>.ts.net` in the VM again: it installs the server's
version and keeps the token.

If the server runs a development build, there is no release to download. Build one from the
server's commit (`make dist ARCH=arm64`), copy it in with
`limactl copy dist/swbctl-linux-arm64 switchboard:swbctl-linux-arm64`, and add `--binary ~/swbctl-linux-arm64`.
Don't turn on Rosetta or other x86 emulation in the VM: such a build could then replace itself with
the server's x86-64 one.

## Take it away again

1. **Settings → Machines → Remove machine**, and wait until it is gone from the list.
2. `limactl delete --force switchboard` on the Mac.
3. Remove the VM's device in Tailscale's admin console.
4. `sudo pmset -a disablesleep 0`, if you turned it on.

<!-- source: internal/setup/setup-host.sh; internal/api/assets/install-machine.sh; internal/core/machineapi.go (hello); internal/core/runtime.go (--memory); internal/chatvm/capability.go; internal/chatdev/prepare.go; Lima 2.3: templates/default.yaml, website/content/en/docs/config/network/user.md -->
