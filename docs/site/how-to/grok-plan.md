---
title: Use your Grok plan
description: Run your agents on your Grok (xAI) plan with your personal API key and the Grok Build SDK, with the key kept on the server and out of the agents' containers.
sidebar_position: 5
tags: [how-to, models, providers]
---

# Use your Grok plan

Agents can run on your **Grok plan**, an xAI subscription, with your **personal API key**. Each
chat runs xAI's own [Grok Build SDK](https://docs.grok.com/build/agents-window/sdk/typescript),
and the models are the ones xAI lists for your account.

:::warning Read before you connect it

- **Not checked with a real account yet.** It was built from xAI's documents and run against a
  stand-in for xAI. See [Not checked yet](#not-checked-yet).
- **xAI's terms.** They let you use the SDK with your plan for your own work. They also say the
  SDK isn't a general chat-completions API, and bar lending your plan to others and use by
  "automated or non-human means". Switchboard runs its own agent on the SDK's custom tools, which
  the documents describe but don't name as a use. The risk to your account is yours.

:::

## Connect it

1. Make a **personal** API key at [grok.com/dashboard/api-keys](https://grok.com/dashboard/api-keys)
   with only **Run agents** and **Sign in to the Grok Build CLI and SDK**, and an expiry date.
2. **Settings → Models** → **Add a provider** → **Grok plan**, and paste the key. The
   server checks it with xAI and lists your account's models.
3. Confirm **You're using your Grok plan**. No chat uses the plan before that.

Requests past what your plan includes may cost extra: on
[xAI's dashboard](https://grok.com/dashboard/usage), turn off automatic top-ups and set a low
spending cap.

A server has one Grok account at a time. **Replace key** takes a new key; one of another account,
or one xAI gives no email address for, asks for your confirmation again.

## What it may be used for

- **Your chats and their agents**, once you confirmed it.
- **Automations** only after you turn on **Allow automations** as well. Mind the terms above.
- **Never Switchboard's own calls**: chat titles, model tests, memory search and Operator need
  another provider.

Don't connect a plan on a server other people use.

## How a chat runs

OpenCode stays the agent: it holds the conversation and runs every tool, with Switchboard's
permissions. The SDK runs beside it in the chat's container and is given OpenCode's tools only,
none of its own. Each model request goes to it, and its calls to xAI go through the chat's gateway.

- **Effort** is offered when the model has a parameter for it with levels Switchboard knows.
  Its other parameters stay as xAI's default variant sets them.
- **Images** aren't sent: xAI's list doesn't say which models see them.
- After a compaction, a restart or a stopped turn, a new SDK agent starts from the conversation
  written out as text, so that message uses more tokens than the next.

## Limits and usage

When xAI refuses a request for a limit, the chat stops and says **Usage limit reached**, with a
link to [xAI's usage page](https://grok.com/dashboard/usage). It doesn't try again by itself,
doesn't switch to the project's fallback model and doesn't use another key. Send a message to
carry on.

xAI gives an app no figure for how much of the plan is used. **Settings → Usage** shows whether
the plan works, when it last hit a limit, and the turns and tokens this server counted. The
tokens are the SDK's own count, which it gives once a turn, at its end: a turn that was stopped or
failed isn't in either. How full the context is, is an estimate.

## The key

- **It stays on the server**, encrypted, and is sent only to `api.cursor.com` and
  `api2.cursor.sh`; whatever address the database holds is ignored. The SDK in the container has a
  placeholder, which the gateway replaces with a short-lived session.
- **Only the calls a chat needs go out.** The SDK's telemetry and xAI's cloud agents are refused.
- **It isn't in backups.** After a restore, connect the plan again.
- **Disconnect** removes it here. xAI still takes it until you delete it on
  [the key page](https://grok.com/dashboard/api-keys).

## Not checked yet

- Which models and parameters a real account lists, and whether their limits and errors look as
  the documents say.
- A reply and a tool call from a real model. The real SDK was run as far as sending its prompt.
- That `api2.cursor.sh` takes the SDK's runs: xAI's
  [network page](https://docs.grok.com/build/agents-window/enterprise/network-configuration) names `api5.cursor.sh`
  for agent requests. If the first message fails though the key connected, look here first.
- That requests are charged to the plan's included use.
- Whether the SDK does without the settings service the gateway leaves out.

To try it: use a key that expires in a day, send one plain message, then one that needs a tool
("list the files here"), look at the usage page for what was charged, and delete the key.

## For development

`go run ./internal/grokstandin/cmd` plays xAI at `http://127.0.0.1:4556`; start the server with
`SB_GROK_PLAN_API=http://127.0.0.1:4556` to use it. Chats then need the stand-in's SDK in their
image: see `internal/grokstandin/sdk/README.md`.

<!-- source: internal/core/grokplan.go, internal/core/grokrelay.go, internal/core/plans.go, runner/grokbridge.ts, runner/groksession.ts, runner/grokproc.ts, images/base/Dockerfile (sbbase-grok), internal/grokstandin -->
