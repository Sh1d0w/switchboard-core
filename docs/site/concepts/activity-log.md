---
title: Activity log
description: What a chat's agent ran and which hosts it reached, where that record comes from, and how long it stays.
sidebar_position: 9.7
tags: [concepts, agents, security]
---

# Activity log

Every chat keeps a log of what its agent did. Open it from the chat header's **•••** menu:
**Activity log** (Android: the **•••** sheet).

- **Commands**: every shell command the agent ran, with when it started, how long it took and
  how it ended. Open one for its whole text, its folder and its output.
- **Network**: every host the agent reached or was refused, from its container, its browser,
  its Android device or its Docker. Open one for the stretches it was busy in, or why it failed.

Both can be searched and narrowed to what **Failed**, and **Copy as JSON Lines** copies what
the filter keeps. `swbctl audit <chat>` prints the same, and [Operator](operator.md) can answer
questions from it ("which hosts did this chat call?").

## How far to trust it

The **network** is recorded by the proxies all of a chat's traffic goes through, outside its
container, so the agent can't change it. They see the host and port, not what is inside: no
method, path, query, header or content is kept, for plain HTTP either.

The **commands** are what the agent's harness reported from inside the container. A hostile
agent could hide or fake entries, and the commands a script starts itself aren't listed.
Project secrets are masked; anything else typed into a command is kept as typed, as in the
transcript.

Model requests, connected tools, web search and pushes run on the server, not in the
container, so they aren't under Network. A consult agent works in another chat's container:
what it reaches is logged with that chat.

Connections are counted, or for plain HTTP each request. A host with none was served from the
machine's image cache.

## How long it stays

As long as the chat: it stays when the chat is archived or marked done, and goes when the
chat or its project is deleted, by hand or by [retention](done-archive-retention.md). Chats
from before the log have their commands, without how long they took, and no network.

<!-- source: internal/core/audit.go, internal/core/netlog.go, internal/store/netlog.go, internal/api/audit.go -->
