---
title: Connect Jira, Linear, GitHub and other tools
description: Add a remote MCP server for every project or for one project, sign in to it, choose which projects and tools its agents may use, and sign in again when you need to.
sidebar_position: 6.5
tags: [how-to, connected-tools, mcp]
---

# Connect Jira, Linear, GitHub and other tools

Agents can use outside services, such as Jira, Linear and GitHub, through their remote MCP
servers. You add a server and sign in once: in **Settings** for every project (your Google
account, say), or in a **project's settings** for that project alone (one client's Jira, one
app's Sentry). Each project then picks which of its tools its agents may use. How it works
and why it's safe: [Connected tools](../concepts/connected-tools.md).

What you need: the desktop app (or `swbctl`), an account on the service, and a project whose
network policy isn't **No network**.

<!-- source: Sh1d0w/switchboard:src/McpConnections.qml, McpConnect.qml, McpProjectSection.qml, McpTools.qml; internal/core/mcp.go (McpCatalog); internal/core/mcpoauth.go -->

## Connect Jira (and Confluence)

1. Open **Settings → Connections** and scroll to **Connected tools**. Press **Add a tool
   server**.
2. Pick **Jira and Confluence**. The name and address fill in.

   ![Add a tool server: Jira and Confluence, with Atlassian's two endpoints](../assets/connected-tools-add.png)

3. Choose the **address**. Atlassian's own documents disagree on which endpoint to use, so
   the dialog offers both, with what each asks for:
   - `https://mcp.atlassian.com/v1/mcp/authv2`: Jira, Confluence and Compass, read and write
     (the default);
   - `https://mcp.atlassian.com/v2/mcp`: about 40 scopes, including delete and manage.

   Pick the first unless you need more.
4. Decide **On for every project**. On, every project's agents get it (a project can switch
   it off for itself). Off, only the projects you switch it on in do, and the others' agents
   don't carry its tool names in their instructions. For a Jira only one project uses, add
   it [in that project instead](#give-one-project-its-own-server).
5. Leave **Client ID** empty: Atlassian registers Switchboard on its own. Press **Continue**.
6. The dialog shows **It will ask for:** and the scopes. Check them, then press **Continue in
   browser**.
7. Your browser opens Atlassian's sign-in page. Sign in and approve Switchboard. The browser
   then says you can close the tab, and the dialog carries on by itself. The row in Settings
   shows **Connected** with "Signed in · 23 tools", and its **Everywhere** switch.
8. Open the project's settings (Ctrl+,), go to **Network & tools** and find **Connected tools**.
   The server is under **Everywhere** (switched on for this project) or **Off everywhere**
   (switch it on here). Every chat, agent and automation in the project can use the servers
   switched on.

   ![Project settings → Network & tools → Connected tools: Google on everywhere, the project's own Sentry and Jira, Linear off everywhere](../assets/connected-tools-project.png)

9. Press **Choose tools** to see each tool. Reading tools start at **Allow** and the rest at
   **Ask**; change any of them, or use **Allow all** / **Ask all** for a group. Changes apply
   at once.

   ![Choose tools: Allow, Ask or Off per tool](../assets/connected-tools-choose.png)

Every chat in the project shows them in its dock: the **Tools** pill, after **Skills**, counts
the servers on for the project (on Android too). It adds a red alert when one can't be
reached and a yellow one when one needs a sign-in; it's dimmed when none are on, and dimmed
with an unplugged plug when the project has no network. Click it (tap on Android) for the list,
each server with its host, its tools' Allow / Ask / Off counts and its state, and **Choose in
project settings**.

Now ask an agent in that project something like "what's in SWB-142?". In the chat you'll see
**Using Jira and Confluence · getJiraIssue**. When an agent wants to create or change
something, an approval card shows the exact arguments:

![An approval card: Jira wants to create an issue](../assets/connected-tools-approval.png)

**Approve** runs exactly that, **Approve and always allow this tool** also lets the tool run
without asking in this project from now on, and **Decline** refuses. The agent doesn't wait:
it carries on, and the result reaches it when you decide.

## Give one project its own server

For a service each project uses with a different account or site (a Jira per client, a
Sentry per app), add it in the project rather than in Settings:

1. Open the project's settings (Ctrl+,) → **Network & tools** → **Connected tools**.
2. Under **This project's own**, press **Add a tool server for this project**. The dialog is
   the same as in Settings, and says **This project's own**: only this project's agents can
   use it, and it's removed with the project.

   ![Add a tool server for this project](../assets/connected-tools-add-project.png)

3. Sign in as above. Its row has **Sign in** (or **Replace key** when its key is refused),
   **Read its tools again**, **Choose tools**, **Remove** and a switch.

Settings → Connections → Connected tools lists these under **Projects' own tools**, grouped by
project and read only, with **Open its settings** to manage them. Two projects can each have a
"Jira": agents see them as `jira` and `jira-2`, each only in its own project.

## Keep a server out of most projects

Every server a project gets puts its tool names in each agent's instructions. The project's
Connected tools section says what that costs, for example "41 tools in agents' instructions
from 4 servers · about 370 tokens", and Settings names the servers on everywhere.

- Rarely needed everywhere: switch its **Everywhere** switch off in Settings, then switch it
  on in the projects that need it. (Settings says "used by 2 projects".)
- Needed almost everywhere: leave it on, and switch it off in the projects that don't. A
  project's own choice stays when the Everywhere switch changes.
- Tools a project never uses: set them to **Off** in **Choose tools**; they leave the list.

## Connect Linear

Linear works in the browser or with a personal API key.

**In the browser:** **Add a tool server → Linear**, keep **In the browser**, **Continue**,
check the scopes (`read`, `write`, `offline_access`), then **Continue in browser** and approve
in Linear.

![Linear: the scopes it will ask for, before the browser opens](../assets/connected-tools-scopes.png)

**With a key:** make a key in Linear (**Settings → Security & access → Personal API keys**),
then choose **With a key or token**, keep **Sent as: Bearer token**, paste the key and press
**Add**. Switchboard tries the key at once by listing Linear's tools, and doesn't save one
Linear refuses.

## Connect GitHub

GitHub's MCP server (`https://api.githubcopilot.com/mcp/`) doesn't let apps register
themselves, so there are two ways in. This is separate from your
[GitHub connection for repositories](connect-git-hosts.md).

**With a personal access token** (the simpler way):

1. Make a token on GitHub (**Settings → Developer settings → Personal access tokens**) with
   the access you want agents to have. A fine-grained token limited to the repositories they
   need is safest.
2. **Add a tool server → GitHub**. **With a key or token** is already chosen. Paste the token
   and press **Add**.

**With a client ID** (sign in in the browser):

1. On GitHub, register an OAuth app with the callback address
   `http://127.0.0.1:33418/callback`. (The dialog shows it under **Register this address
   there**, with a copy button.)
2. **Add a tool server → GitHub**, choose **In the browser**, and enter its **Client ID** (and
   its secret, if you made one).
3. **Continue**, check the scopes, and sign in in the browser.

A client ID you registered only works with port 33418 on your computer. If something else
uses that port, the sign-in stops with "Port 33418 is in use: close what uses it and try
again".

## Connect ElevenLabs

ElevenLabs' MCP server (`https://api.elevenlabs.io/v1/mcp`) needs no client ID of yours —
it accepts Switchboard's own client ID (a client ID metadata document), so the browser
sign-in is the whole way in:

1. **Add a tool server → ElevenLabs** (its address is already filled in), keep **In the
   browser** and press **Continue**.
2. Check the scopes it will ask for (text to speech, voice generation, conversational agents
   and more), then **Continue in browser** and approve in ElevenLabs.

The sign-in comes back to port 33418 on this computer — the address Switchboard's client ID
is registered for: if something else uses that port, free it and try again.

## Add any other MCP server

**Add a tool server → Other…**, then give it a **Name** and its **Address**. The address must
be `https://` and on the public internet: Switchboard refuses addresses on your LAN, your
tailnet or this computer ("This address isn't public"). Then choose how it signs in:

- **In the browser**: Switchboard finds out from the server how to sign in, and registers
  itself when the service allows it. A service that accepts client ID metadata documents
  instead of registration (ElevenLabs) needs no client ID from you — Switchboard signs in
  with its own, through port 33418. Otherwise you'll see "The service doesn't offer a way to
  register: enter a client ID": register an app with the service using the callback address
  shown, and enter its client ID.
- **With a key or token**: choose how it's sent (**Bearer token**, **Basic (user:token)** or
  **Raw value**) and the **Header** (default `Authorization`), then paste the key.
- **None**: for a server that needs no sign-in.

Every tool of a server you add yourself starts at **Ask**, because Switchboard can't trust
what an unknown server says about its own tools. Look through **Choose tools** and allow the
ones you're happy to have run without asking.

## Sign in from another device, or from the terminal

The browser has to come back to `http://127.0.0.1:33418/callback` on the computer that
started the sign-in. When it can't (you signed in on your phone, or you're using `swbctl` on a
server), paste the address instead:

- **In the app:** while it says **Waiting for the browser…**, press **Paste the address
  instead**. After you approve, the browser goes to an address starting
  `http://127.0.0.1:33418/callback?code=…`, which may not load. Copy the whole address from
  the address bar and paste it in.
- **With `swbctl`:**

  ```sh
  swbctl mcp add Jira https://mcp.atlassian.com/v1/mcp/authv2 --preset atlassian --oauth --scope project:<project-id>
  swbctl mcp connect <server-id>
  # It will ask for: …
  # Open this address in a browser and sign in: https://…
  # Paste the whole address it ended on: http://127.0.0.1:33418/callback?code=…&state=…
  swbctl project mcp policy <project-id> <server-id> createJiraIssue=ask getJiraIssue=allow
  # a server for every project: --on, or switch it on project by project
  swbctl mcp on <server-id>
  swbctl project mcp off <other-project-id> <server-id>
  ```

A sign-in has to finish within 10 minutes, and its address works once.

## Sign in again

Sign-ins renew themselves. You only need to act when the service no longer accepts the
sign-in (you revoked it, changed your password, or it expired after a long time):

- The server's row in Settings shows **Sign in again** with the reason (for example "The
  sign-in expired or was revoked").
- **Needs you** shows "Jira needs you to sign in again" in each project that uses it, with
  **Sign in** (opens Settings, or the project's settings for a project's own server) and
  **Dismiss**.
- Meanwhile agents are told the server needs a new sign-in and carry on without it.

Press **Sign in again** on the row (in Settings, or in the project for its own server) and go
through the browser once more. The items in Needs
you close by themselves.

For a server that uses a key, the row says **Key refused** instead: press **Replace key**
on the row and paste a new one (the old one is never shown). After you restore a backup, every server you signed in to in the
browser shows **Sign in again** ("Restored from a backup: sign in again").

## Remove or sign out

- **Disconnect** (or **Forget key**) signs out: Switchboard asks the service to revoke the
  sign-in, and keeps the server and your choices in each project. Press it twice to confirm.
- **Remove** (shown when it isn't connected) deletes the server, its place in every project
  and your tool choices. The call log stays with the chats. A project's own server has
  **Remove** in the project; deleting the project removes it too.
- **Read its tools again** (the refresh button) picks up tools the server added or changed.
- To stop one project using a server, switch it off in that project's **Connected tools**.
  To stop every project that hasn't chosen for itself, switch **Everywhere** off in Settings.

## Troubleshooting

See [Troubleshooting → Connected tools](../troubleshooting.md#connected-tools).
