---
title: Use your ChatGPT plan
description: Run your agents on your ChatGPT plan by signing in with ChatGPT, with the sign-in kept on the server and out of the agents' containers.
sidebar_position: 4
tags: [how-to, models, providers]
---

# Use your ChatGPT plan

Agents can run on your **ChatGPT plan** instead of an OpenAI API key. You sign in at OpenAI in
your browser, under Switchboard's own name, through OpenAI's programme for open-source apps
([Sign in with ChatGPT](https://developers.openai.com/siwc/token-sharing-open-source)). No
login is read from Codex or your browser.

:::info Not checked with a real account yet

Everything here follows OpenAI's documents and was run against a stand-in for OpenAI, never a
real ChatGPT account. See [Not checked yet](#not-checked-yet).

:::

## Connect it

1. **Settings → Models** → **Add a provider** → **OpenAI** → **ChatGPT plan** → **Continue with
   ChatGPT**. Your browser opens OpenAI's page.
2. Sign in and allow Switchboard to use your plan. The page sends you back to the app. If the
   browser can't reach the app, copy the address it ended on and paste it.
3. Confirm **You're using your ChatGPT plan**. No chat uses the plan before that.

OpenAI's documents name the **Plus** and **Pro** plans. Others can try: OpenAI decides. When it
refuses, its page opens a second time and says why, and nothing is connected.

The models are the ones OpenAI lists for your account. Pick one as you would any other; the
plan and an OpenAI API key are separate providers, and one never stands in for the other.

A server has one ChatGPT account at a time. **Use a different account** replaces it.

## What it may be used for

- **Your chats and their agents**, once you confirmed it.
- **Automations** only after you turn on **Allow automations** as well. Until then an automation
  whose model is on the plan doesn't start and says why. This covers scheduled memory tidies.
- **Never Switchboard's own calls**: chat titles, model tests, memory search and Operator need
  another provider. A plan's model can be a project's [advisor](../concepts/advisor.md).

[OpenAI's terms](https://openai.com/policies/sign-in-with-chatgpt-terms/) allow requests that
come from your own activity or automations you expressly authorised, from a server only you
control. Don't connect a plan on a server other people use, or one someone else hosts for you.

## Limits

When OpenAI refuses a request for a limit, the chat stops and says **Usage limit reached**, with
a link to [ChatGPT's usage page](https://chatgpt.com/settings/usage). It doesn't try again by
itself, doesn't switch to the project's fallback model and doesn't use an API key. Send a
message to carry on.

OpenAI tells an app only **that** a limit was reached: not how much is used, which window it is
or when it ends. A limit may also be the share of your plan you allow Switchboard, which you set
on that page. So **Settings → Usage** shows what is known: whether the plan works, when it last
hit a limit, and the requests and tokens this server counted.

## The sign-in

- **It stays on the server**, encrypted, and is sent only to `auth.openai.com` and
  `api.openai.com`; whatever address the database holds is ignored. Containers and other
  machines never have it: a chat's requests go to its gateway, which adds it.
- **It isn't in backups.** After a restore, sign in again; your choices and Switchboard's
  registration are kept.
- **The server renews it** about every hour. If OpenAI refuses, the provider says **Reconnect**.
  The sign-in is kept, your chats go on until its last hour ends, and the next message after ten
  minutes asks OpenAI once more. OpenAI out of reach changes nothing. Other apps' developers
  [report refusals](https://github.com/openai/sign-in-with-chatgpt-devkit/issues/5) after a few
  idle hours, so expect to reconnect now and then.
- **Disconnect** ends the sign-in at OpenAI and removes it here; only Switchboard's registration
  for that account is kept. If OpenAI doesn't confirm, the
  app says so: remove Switchboard in ChatGPT's settings too. Chats set to its models stop, and say so,
  until you sign in again or pick another model.

## Not checked yet

- Signing in, replies, renewal and limits with a real account.
- How the agent's tools are sent. OpenAI's
  [preview limitations](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations)
  ask for them in an `additional_tools` item, which the gateway makes.
- Requests over about 1 MiB (a long chat, or one with large images). OpenCode's source says
  OpenAI refuses them uncompressed, and Switchboard doesn't compress them. If refused, the chat
  says that it has grown too large.

## For development

`go run ./internal/chatgptstandin/cmd` plays OpenAI at `http://127.0.0.1:4555`; start the server
with `SB_CHATGPT_PLAN_API=http://127.0.0.1:4555` to use it.

<!-- source: internal/core/chatgptplan.go, internal/core/chatgptid.go, internal/core/planstop.go, internal/core/llm/shape.go (ShapeChatGPTPlan), internal/store/chatgptplan.go, internal/chatgptstandin -->
