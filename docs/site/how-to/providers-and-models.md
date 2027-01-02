---
title: Add providers and models
description: Connect your own model server or Anthropic, OpenAI and Google, test models, set context sizes and prices, switch models, and set a fallback.
sidebar_position: 1
tags: [how-to, models, providers]
---

# Add providers and models

A **provider** is a model endpoint plus an optional API key. Switchboard reads its model
list, and every model becomes something a chat can use. Keys stay on the control plane:
containers reach models only through the gateway, which adds the key.

<!-- source: internal/core/providers.go; internal/core/kinds.go:18-63; Sh1d0w/switchboard:src/ModelsPane.qml:47 -->

## Kinds of provider

| Kind | `--kind` | Base URL | Key |
|---|---|---|---|
| **Self-hosted** (any OpenAI-compatible server: vLLM, llama.cpp, LM Studio, Ollama's `/v1`…) | `openai-compatible` (default) | yours, e.g. `http://box:8000/v1` | optional |
| **Anthropic** | `anthropic` | `https://api.anthropic.com/v1` | required |
| **OpenAI** | `openai` | `https://api.openai.com/v1` | required |
| **Google** (Gemini) | `google` | `https://generativelanguage.googleapis.com/v1beta` | required |
| **Claude subscription** (Pro or Max, through Claude Code) | `claude-subscription` | `https://api.anthropic.com/v1` (fixed) | the token `claude setup-token` prints |
| **ChatGPT plan** | `chatgpt-plan` | `https://api.openai.com/v1` (fixed) | none: [you sign in](chatgpt-plan.md), in the desktop or Android app |
| **Grok plan** (an xAI subscription, through the Grok Build SDK) | `grok-plan` | fixed | [your personal API key](grok-plan.md) |

For a vendor, the base URL is filled in for you; a custom one must end in the same path
(`/v1` or `/v1beta`). OpenAI's list is filtered to models an agent can work with (no
embedding, audio, image or search models).

<!-- source: internal/core/kinds.go:34-63,102-126,189-215 -->

**OpenRouter** has its own guided setup (sign in through the browser, then choose models
from its catalog): see [Connect OpenRouter](openrouter.md).

## Add one in the app

1. **Settings → Models** (Ctrl+,).
2. Under **Add a provider**, pick **Self-hosted**, **Anthropic**, **OpenAI** or **Google**.
   For a vendor, **Get a key** opens its key page.
3. Enter a name, the address (self-hosted only) and the key, then **Add provider**.

![Settings → Models](../assets/settings-models.png)

The provider appears as a card with its models. Use ↻ to re-read the model list, and the
trash icon to remove it.

Each provider has a name of its own (one line, at most 60 characters), unique whatever the
case: two Anthropic accounts can be **Work** and **Personal**. **Rename** on the card changes it
in place; the name shows wherever a model's account does (the model picker, @mentions, the
agents' model list). A server that had two providers with the same name renamed the later ones
"Name (2)", "Name (3)" once, by creation order. API: `PATCH /api/v1/providers/{id}` `{"name"}`.

<!-- source: Sh1d0w/switchboard:src/ModelsPane.qml:47-375 -->

## Add one from the terminal

```sh
swbctl provider add box http://box:8000/v1          # asks for the key (Enter: none)
swbctl provider add claude --kind anthropic         # asks for the key, without echo
printenv OPENAI_API_KEY | swbctl provider add gpt --kind openai --key-stdin
printenv GEMINI_API_KEY | swbctl provider add gemini --kind google --key-stdin
swbctl provider list
swbctl models
```

<!-- source: internal/cli -->

**The server makes the calls**, not your laptop. Give an address the control plane can reach,
for example a model server on another tailnet machine served on its tailnet address, ideally
with a key.

## Test a model

Press **Test** (or `swbctl models --test <model-id>`).

- For a **self-hosted** model, the test probes **tool calling**, **reasoning** output and
  **vision**. Vision is checked with a known-answer image, because some endpoints accept
  images and silently drop them.
- For a **vendor** model, one short call is enough; the vendor's list says what each model
  can do.

The results show as chips: **tools** / **no tools**, **vision** / **no vision**,
**reasoning**. Agents need tool calling: the model picker shows models without it as
**chat only**. A self-hosted model that reasons then takes a reasoning effort (low, medium,
high); see [Reasoning effort](#reasoning-effort).

To check a model the way a coordinator uses it, from a checkout:

```sh
SB_LIVE_MODEL=http://host:8888/v1 SB_LIVE_MODEL_NAME=<model id> \
  go test ./internal/core -run TestLiveModel -v
```

It sends a coordinator's real request (its instructions, OpenCode's tools and every
Switchboard tool): asked to have an agent do something, the model must start one; asked to
clear its todo list, it must call `todowrite`. Worth running after updating the server that
serves a self-hosted model: a broken server can still pass the capability test, which only
sends short requests.

<!-- source: internal/core/providers.go:78-186; Sh1d0w/switchboard:src/ModelsPane.qml:99-157; Sh1d0w/switchboard:src/ModelPicker.qml -->

## Context size and compaction

Every model has a context size: what the endpoint reports, the one you set, or a default of
**128k** (shown as `ctx ?`). Set it with the `ctx` field next to the model (4,096 to
10,000,000 tokens; empty uses the endpoint's).

Agents keep room for a reply (a quarter of the context, at most 32k tokens; on a Claude
subscription a reply can be longer, up to Claude Code's own limit). As the
conversation nears the limit, the agent summarises it and carries on; the chat shows a
"Context compacted…" line you can expand. Changing a model's context size reloads running
chats' agents after their current turn, keeping the conversation.

<!-- source: internal/store/store.go:235-238; internal/core/agentcfg.go (outputLimit, compactReserve); internal/api/api.go:85-131 -->

## Prices and usage

Press the price tag next to a model to set its prices in USD per million tokens: input,
cached input and output. **Settings → Usage** then shows what they cost, with the prices a
model had when it was used. The gateway reads usage from every response, streamed or not.

The page covers today, 7 days, 30 days or 1 year: the tokens (the cache included) against the
period before (not for a year), today so far, the API cost and the top model, then a chart, and the split by
account, model and project. Press a project to see its models. Pick accounts and models at the
top, or press one in the lists, to see only those. A Claude subscription also shows
[its plan's limits](claude-subscription.md#your-plans-limits).

Requests are kept one by one for 30 days, then as one total per day, project and model for a
year. After that they're deleted. An [export](../reference/rest-api.md#export) has the single requests
of the last 30 days only.

![Settings → Usage](../assets/settings-usage.png)

API: `PATCH /api/v1/models/{id}` with `price_in`, `price_cached`, `price_out` and/or
`context`; `GET /api/v1/usage`, `GET /api/v1/usage/report`.

<!-- source: internal/api/api.go:85-131,345-356; Sh1d0w/switchboard:src/ModelsPane.qml:158-225; Sh1d0w/switchboard:src/UsagePane.qml; internal/core/meter.go; internal/core/usagereport.go -->

## Switch a chat's model

Click the model chip in the composer, or press **Ctrl+P** → Switch model on the desktop, and pick another model. The list
groups models by account, with older versions folded under **older models**; type to search by model or account
("opus work"). The chip shows the model (with its account when more than one has it) and, for a
model with effort levels, the level in effect; the picker sets both (see
[Reasoning effort](agent-model.md#reasoning-effort)).

![The model picker](../assets/model-picker.png)

Your files and branch stay as they are. The agent session restarts on the new model with a
**hand-off brief**: the last 16 messages of the conversation (yours, the agent's and other
agents'), at most 16 KB. The chat shows a "Switched model" line. Private reasoning, the
structured tool history and the prompt cache don't carry over, so for a big change of model
mid-task, an agent on the other model is often better.

From the terminal: `swbctl model <chat-id> <model-id>`.

Typing `@` in the composer and picking a model does the same in any chat but the project's
main chat (where a mention means "run that work on this model"; see
[Choose a model for an agent](agent-model.md#pick-the-exact-model-with-)).

### Reasoning effort

For a model that takes effort levels (`caps.efforts`: Anthropic's model list and OpenRouter's
catalog say which; a self-hosted model that reasons takes low, medium and high), the effort sits in
the model chip itself: five bars and the level in effect after the model's name. Click the chip for **Default**
and the levels, low to high (the model picker has the same row, to switch both at once). It applies from the chat's next model request and re-reads
the conversation once. Switching to a model that doesn't take the chat's effort clears it.
**Project settings → Models → Default model** has one beside the model, for chats that have none,
used only with models that take that level. Switchboard's gateway adds it to each request (Anthropic:
`output_config.effort`; OpenRouter: `reasoning.effort`; self-hosted: `reasoning_effort`);
without one, nothing is sent and the vendor's or the server's default holds.

From the terminal: `swbctl effort <chat-id> <level|default>`.

<!-- source: internal/core/runtime.go:1033-1105 (setModel, handoffBrief); internal/core/effort.go (effortFor, selfHostedEfforts); internal/core/shape.go (shapeBody); internal/core/kinds.go (selfHostedEfforts); internal/cli -->

## The model agents start on

In **Project settings → Models → Agent model**, pick the model the project's agents run on.
The coordinator (and any agent that starts agents) gives it to every agent it starts, unless
your message names another model, in words or with an @-mention; a memory rule naming a model
doesn't override it. **Same as the chat that starts them** (the default) keeps agents on the
model of the chat that started them. If the model is later removed or can't use tools, agents
fall back to that.

The effort beside it (one of that model's levels) is the one those agents run at. **Default** gives
them none of their own: the effort of the chat that starts them when they run its model, else the
project's default effort when their model takes it, else the model's own.

`swbctl project set <id> --agent-model <model-id> --agent-effort <level>` (`""` clears either)

<!-- source: internal/core/modelres.go (spawnModel, agentModel); Sh1d0w/switchboard:src/ProjectDialog.qml -->

## A fallback when a provider keeps limiting you

In **Project settings → Models → When rate-limited**, choose **Switch to …** a
model. A chat switches to it (with the usual hand-off brief and a note to carry on with its
task) when its provider asks it to wait **a minute or more**, or limits it in **three
separate spells within two minutes**. Each chat switches once and never back on its own.
Without a fallback, OpenCode keeps retrying and the chat shows that it's being rate limited.

`swbctl project set <id> --fallback-model <model-id>`

<!-- source: internal/core/usage.go:39-110; Sh1d0w/switchboard:src/ProjectDialog.qml -->

## Memory search by meaning

Any provider that serves an OpenAI-compatible `/embeddings` endpoint can power memory
search by meaning: **Settings → Models → Memory search → pick the model → Use**. See
[Project memory](../concepts/memory.md#search).

## Subscriptions

A **Claude** subscription (Pro or Max) can run your agents, through the official Claude Code:
see [Use your Claude subscription](claude-subscription.md), and read its warning first:
Anthropic's terms may not allow a plan's token to be stored and used this way, and the risk
to your account is yours. A **ChatGPT** plan can too, by signing in with ChatGPT: see [Use your ChatGPT plan](chatgpt-plan.md).
So can a **Grok** plan, with your personal API key: see [Use your Grok plan](grok-plan.md).
