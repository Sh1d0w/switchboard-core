---
title: Choose a model for an agent
description: Agents run on their parent's model; name another one ("use Opus 5.5 for the review") and the chat starts the agent on it.
sidebar_position: 7
tags: [how-to, models, agents]
---

# Choose a model for an agent

<!-- source: internal/core/tools.go:37-38, internal/core/modelres.go:128-345, internal/core/agentcfg.go (renderPreamble) -->

By default an agent runs on the **model of the chat that started it**: the main chat's
agents on its model. Agents can't start agents of their own; if one needs another agent on
a different model, it asks the coordinator, which starts it, on that model only when your
instructions (a message of yours or a memory rule) allow it.

To use another model, say so: *"Have a reviewer on Opus 5.5 check it"*, *"use Fable 5.2 for
the tests"*. The agent passes the model to `switchboard_spawn_agent`, and the agent's card
shows it with its price: **Agent · reviewer · OpenRouter · Claude Opus 5.5 · $4/$20/M**.

Any model set up in **Settings → Models** can be named. Agents that can start agents see a
short **Models you can give agents** list in their instructions (name, id, vision,
reasoning, context, price; at most 12, their own first).

## Pick the exact model with @

Type `@` in the composer and pick a model from the list (grouped by account). In the main
chat, *"review it with @Claude Opus 5.5 · Work"* starts the reviewer on exactly that model on
the **Work** account: the coordinator gets the model's id with your message, so a model of the
same name on another account is never picked instead. The ` · Work` part is added only when
another account has a model with that label. The first agent the coordinator starts without
naming a model runs the one you mentioned, even a few turns later (after asking you a question,
say), so it can't land on the default by leaving it out; after that it must name the model for
each agent. Mention two models ("plan with @A, review with @B") and it must say which agent
gets which. Your next message replaces what you mentioned before. If an agent still ends up on the wrong model, the coordinator stops it (it can stop the
agents it started) and starts it again; it can't start a second agent with the very same task
while the first is there.

In any other chat (a plain chat, or an agent's chat you're talking to), a mention asks that model
as a **consult agent**: it works in that chat's container and workspace, alongside it, reports
back to it and then ends ([Consult agents](../concepts/consult-agents.md)). The chat keeps its own
model (to switch it, use Ctrl+K). Mention one model there; two are refused. Mentioning the chat's
own model only names it.

From the command line: `swbctl send <chat> "review it with" --mention <model-id>` (the server
writes the `@` token and appends it). A mentioned model that has been removed since is refused
("no longer available"); pick another.

## Reasoning effort

Models that let you choose how hard they think (Anthropic's, many on OpenRouter, and
self-hosted models that reason) show the level in effect. On the desktop and Android it's inside the
chat header's **model chip**, after the model's name (a small gauge and "High", or
"Default"); click or tap the chip, or press **Ctrl+K** on the desktop, and the model picker's effort row sets it,
with **Default** and the levels the model takes (low, medium, high, xhigh, max…), ← and →
to choose (desktop), alone or with another model at once. When the header is narrow the level leaves
the chip and the **•••** menu's (Android: the **•••** sheet's) **Model & effort…** row shows it. Android also keeps an
**effort chip** beside the composer's model chip; tap it for the levels. A project's **Default effort**
(project settings) applies to chats that set none, when their model takes that level.
Changing it re-reads the conversation once (the provider's prompt cache doesn't carry over).

A self-hosted model takes low, medium and high once its capability test saw it reason (the
**reasoning** chip). Switchboard sends the level as `reasoning_effort`, which OpenAI-compatible
servers read. **Default** sends none, so the server's own default holds; some servers then
barely reason, so set a project's **Default effort** for them (or the server's own default:
squid5090 takes `--effort`).

More effort isn't always better for an agent. In a small eval of inkling-2-mini fixing two real
bugs from this repository, **high** passed 2 of 10 runs and **none or low** 6 of 12, with
about 1.8 times the tool calls at high (94 against 53 a run). The sample is small, but nothing
in it favoured high: keep a small model on low for agent work and raise it for single questions
that need deep reasoning.

Agents get their parent's effort when they run the parent's model, and their model's default
otherwise. Ask for one and the coordinator passes it: *"review it on Opus 5.5 at max
effort"*. The **Models you can give agents** list shows each model's range ("effort low–max").

<!-- source: internal/core/effort.go (effortFor, selfHostedEfforts); internal/core/kinds.go (selfHostedEfforts, selfHostedCaps); internal/core/shape.go (shapeBody) -->

## How a name is resolved

`spawn_agent(model=…)` takes an exact id or a name, and only considers models that call
tools and aren't embedding models. It tries, in order, and the first step with a match
decides:

1. the **exact id** (`pv_…/anthropic/claude-opus-5.5`);
2. the **exact name** or the vendor's label (`anthropic/claude-opus-5.5`, "Claude Opus 5.5");
3. the **same words** as the name, its last part, or the label ("claude opus 5.5");
4. **every word you gave** among the model's words (its name, label and provider's name): the
   model with the fewest words left over wins ("fable 5.2" picks `claude-fable-5.2`, not
   `claude-fable-5.2:batch`). This step only picks when the name says enough: a family and a
   version ("opus 5.5"), or all but one of the name's words ("inkling mini").

Rules that keep it predictable:

- **Versions are whole words.** "Opus 5" never matches Opus 5.5.
- **Too little is refused.** "pro", "o3", "5", "gpt" or "mini" alone don't pick a model: the
  agent gets the candidates.
- **The same model on two providers**: the spawning chat's provider wins; or name the
  provider ("opus 5.5 via openrouter").
- **Ambiguous or unknown is refused, with the candidates**, so the agent picks one or asks
  you. It never substitutes another model.
- A model known not to call tools, or an embedding model, named exactly, is refused with the
  reason.
- A model id that no longer exists (a removed model or account) is refused as removed: the
  agent asks you rather than guessing by its words.
- The list in the agents' instructions says whose account a model is on (`on account "Work"`)
  when two accounts have the same model.

```mermaid
flowchart TD
  s[spawn_agent] --> given{model given?}
  given -- no --> inh[Inherit the parent's model]
  given -- yes --> id{Exact id, name or label?}
  id -- yes --> use[Start the agent on it]
  id -- no --> same{Same words as a name?}
  same -- yes --> use
  same -- no --> words[Models with every word;<br/>fewest left over]
  words -- none --> none[Refuse: no match, with what there is]
  words -- tie --> tie{One on the parent's provider?}
  tie -- yes --> enough
  tie -- no --> amb[Refuse, with the candidates]
  words -- one --> enough{Names it well enough?}
  enough -- yes --> use
  enough -- no --> vague[Refuse as too vague, with the candidates]
```

## Check a name yourself

```sh
swbctl models --resolve "opus 5.5"     # prints the model id, or why not
```

`GET /api/v1/models/resolve?q=opus%205.5` does the same. Switching a chat's model yourself
(Ctrl+K) picks an exact model.

## Make it a habit

Tell the main chat once, *"always review with Opus 5.5"*: it saves the rule to project
memory, and later chats follow it.

## Related

- [Connect OpenRouter](openrouter.md)
- [Add providers and models](providers-and-models.md)
- [Agent tools reference](../reference/agent-tools.md)
