# Recipe: a Unity project

Chats of a Unity project need the editor in the project's image and an activated license in
each container. Switchboard keeps the license credentials out of the agent's reach: they're
**start** secrets, which only the project's start hook sees, and which are deleted before the
agent starts.

> **Status.** The parts Switchboard does are verified: every chat container on a machine
> has the same hostname (`switchboard`) and the same `/etc/machine-id`, so a per-machine
> license sees one machine per Switchboard machine rather than one per chat. Unity's
> activation itself has **not** been run here (it needs your license); the steps follow
> GameCI's documented setup. Report back what happens and this page gets corrected.

## 1. Bootstrap: install the editor

Pick the version on <https://unity.com/releases/editor/archive> and copy the **Linux**
editor download link (it contains the version's changeset). Project settings → Image → Bootstrap script:

```sh
apt-get update -qq
apt-get install -y -qq --no-install-recommends ca-certificates curl xz-utils cpio \
  libglu1-mesa libxi6 libxrender1 libxtst6 libgtk-3-0 libnss3 libasound2 libgbm1
UNITY_URL="https://download.unity3d.com/download_unity/<changeset>/LinuxEditorInstaller/Unity-<version>.tar.xz"
mkdir -p /opt/unity
curl -fsSL "$UNITY_URL" | tar -xJ -C /opt/unity
ln -sf /opt/unity/Editor/Unity /usr/local/bin/unity-editor
```

The image builds once (several GB) and every chat of the project reuses it. Add modules you
build for (Android, WebGL) the same way from the archive page's links. iOS builds need macOS,
which Switchboard machines don't offer yet.

## 2. Secrets: the license

Project settings → Environment → Secrets, scope **start**:

- **Personal:** activate once in Unity Hub on your own computer (Preferences → Licenses →
  Add → Get a free personal license), then store the content of `Unity_lic.ulf` as
  `UNITY_LICENSE`. It's in `~/.local/share/unity3d/Unity/` on Linux,
  `/Library/Application Support/Unity/` on macOS and `C:\ProgramData\Unity\` on Windows.
- **Pro / Plus:** `UNITY_SERIAL`, `UNITY_EMAIL`, `UNITY_PASSWORD`. Return the seat in Unity
  Hub on your own computer first if you don't want to use two.

## 3. Start hook: activate

Project settings → Environment → Start hook:

```sh
# The hook runs with an empty HOME of its own; $SB_HOME is the chat's home, where the editor
# looks for the license later.
LIC="$SB_HOME/.local/share/unity3d/Unity"
if [ -n "${UNITY_LICENSE:-}" ]; then
  mkdir -p "$LIC"
  printf '%s' "$UNITY_LICENSE" > "$LIC/Unity_lic.ulf"
elif [ -n "${UNITY_SERIAL:-}" ] && [ ! -f "$LIC/Unity_lic.ulf" ]; then
  HOME="$SB_HOME" unity-editor -batchmode -nographics -quit -logFile - \
    -serial "$UNITY_SERIAL" -username "$UNITY_EMAIL" -password "$UNITY_PASSWORD"
fi
```

The license file stays in the chat's home directory, so a chat activates once and keeps it
across restarts. Activation talks to Unity's servers: give the project **Full internet**, or
an allowlist with Unity's licensing hosts.

## 4. Seats

Unity counts seats per machine. With the shared identity above, chats on one Switchboard
machine should count as one machine; each extra machine in the pool is another. If Unity
reports no free seat, release stale activations at <https://id.unity.com/>.

## Using it

Agents run the editor headless, for example tests:

```sh
unity-editor -batchmode -nographics -projectPath /work/<repo> -runTests -testPlatform EditMode -testResults /tmp/results.xml -logFile -
```

Mention this in the project's memory (`MEMORY.md`) so every chat knows how to build and test.
