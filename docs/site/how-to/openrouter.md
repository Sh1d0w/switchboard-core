---
title: Connect OpenRouter
description: Use hundreds of models through one OpenRouter account, signing in through the browser or with a pasted key, and choose which ones your chats and agents can use.
sidebar_position: 2
tags: [how-to, models, providers]
---

# Connect OpenRouter

[OpenRouter](https://openrouter.ai) gives you many vendors' models through one account and
one key. In Switchboard it's a provider kind of its own (`openrouter`), next to Self-hosted,
Anthropic, OpenAI and Google. You pay OpenRouter; Switchboard records what each request cost.

## Connect your account

<!-- source: Sh1d0w/switchboard:src/OpenRouterConnect.qml, Sh1d0w/switchboard:src/loopbackauth.cpp, Sh1d0w/switchboard:src/backend.cpp (connectOpenRouter), internal/core/openrouter.go:380-506, internal/api/api.go:138-178 -->

1. **Settings → Models** (Ctrl+Shift+S), and under **Add a provider** pick **OpenRouter**.
2. Press **Connect with OpenRouter**. Your browser opens openrouter.ai; sign in and approve.
   You can give the new key a credit limit there.
3. The settings page shows **Waiting for you in the browser…** with **Cancel** while you
   do. When you approve, it carries on by itself: **Connected to https://openrouter.ai/api/v1 ·
   key "…" · $… used**, and the model chooser opens.

How the sign-in works, and why the key stays safe:

- It's OAuth with **PKCE** (S256). The **control plane** makes the one-time verifier and
  keeps it; it never leaves the server except to go to OpenRouter's key exchange.
- The app listens for the browser's return on `localhost` only (127.0.0.1, and ::1 on the
  same port), on a random port, at `/callback/<nonce>`. The nonce is the server's, for this
  sign-in only: the return is matched by that path. Any other path gets a 404. The listener
  closes after one use, or after five minutes.
- The server trades the code for your key at OpenRouter (`POST /api/v1/auth/keys`) and
  stores it encrypted, like every provider key. The app never holds the key, and chat
  containers never see it: the gateway adds it to each request.
- OpenRouter's address is fixed: a provider can't point "OpenRouter" anywhere else, so a
  reconnect or a new key only ever goes to OpenRouter.

**Paste a key instead** takes a key from [openrouter.ai/settings/keys](https://openrouter.ai/settings/keys).
Switchboard asks OpenRouter whether the key works before saving it, and refuses one it
doesn't accept. Once connected, the last step has **Reconnect** and **Replace key**.

## Choose models

<!-- source: Sh1d0w/switchboard:src/OpenRouterModels.qml, internal/core/openrouter.go:131-333 -->

OpenRouter lists hundreds of models, so you pick the ones you want; only those become
models in Switchboard (the model picker, Ctrl+K, project defaults, and the list agents
choose agents from).

- **Search** by name, vendor or id ("claude 5").
- **Filter**: Agent-ready (on by default), Vision, Reasoning, Free, Chosen.
- **Sort** by name, price, context or newest. Routers whose price depends on the model they
  pick ("price varies") sort after the priced ones.
- Each row shows the context size and the price per million tokens, input / output.
- Models that **can't run an agent** are greyed out with the reason and can't be ticked:
  no tool calling, batch only, or no text output.
- **Save** applies your ticks. A model that's still in use (a project's default or fallback,
  or a chat that isn't archived) can't be turned off: switch those first.

**Choose models** on the provider's card in **Settings → Models** reopens the chooser.

## Cost and limits

<!-- source: internal/core/meter.go, internal/core/usage.go:13-66, internal/core/net.go:420-470 -->

- **Settings → Usage** shows OpenRouter's own figure for each request (`usage.cost`), so you
  don't enter prices. The chooser's prices are OpenRouter's too, and follow it.
- When OpenRouter refuses a request for lack of credits (HTTP 402), the chat says so, at
  most once a minute: add credits or raise the key's limit, or switch the chat's model.
- A rate limit, including one OpenRouter reports in the middle of a streamed answer, shows
  the usual notice, and moves the chat to the project's fallback model if you set one.

## Service tier

<!-- source: internal/core/shape.go, internal/core/providers.go (CheckServiceTier), internal/core/usage.go (tierRefused) -->

The provider's card in **Settings → Models** has a **Service tier** for all its requests:

- **OpenRouter default**: nothing is sent; your workspace's default applies.
- **Standard** (`default`).
- **Flex**: cheaper; may be slower, or refused when OpenRouter is busy.
- **Priority**: faster, costs more; falls back to the standard endpoints when it can't.

Switchboard's gateway adds it to every chat completion of that provider. Agents can't choose
a tier: a request that names `service_tier` itself is refused. When OpenRouter refuses a
request sent with a tier (HTTP 403), the chat says so, at most once a minute: that the
workspace doesn't allow the tier when OpenRouter's error says so (set it back to OpenRouter
default, or switch the chat's model), otherwise OpenRouter's own error, with the tier as a
possible cause.
API: `PATCH /api/v1/providers/{id}` `{"service_tier": "flex"}`.

Reasoning effort (the model picker's effort row, a project's default effort) reaches OpenRouter
as `reasoning.effort` on the agent's steps (requests with tools), replacing a
`reasoning.max_tokens` or `reasoning_effort` the agent sent; with none chosen, an effort the
agent sent is taken out, so the model's default holds. The levels each model
takes come from OpenRouter's catalog (`reasoning.supported_efforts`); a model the catalog gives
no levels for has no effort row.

## What a chat can send OpenRouter

<!-- source: internal/core/request.go:199-260, internal/core/request.go:105-160 -->

Only what a chat completion needs: the model (the chat's own), messages, tools, sampling and
reasoning settings, and usage. Switchboard refuses OpenRouter's routing options (`provider`,
`models`, `route`, `preset`, `transforms`), its `plugins` (web search, file parsing,
charged per result) and any tool that isn't one of the chat's own functions
(`"type": "function"`: OpenRouter's server tools, such as its web search, run on its side),
on every network. Files or audio given by URL (OpenRouter would fetch
them) and `:online` models need a project with full internet.

## From the terminal

```sh
printenv OPENROUTER_API_KEY | swbctl provider add openrouter --kind openrouter --key-stdin
swbctl provider enable <provider id> anthropic/claude-opus-5.5 anthropic/claude-fable-5.2
```

## Related

- [Add providers and models](providers-and-models.md)
- [Choose a model for an agent](helper-model.md)
- [REST API: providers and models](../reference/rest-api.md#providers-and-models)
