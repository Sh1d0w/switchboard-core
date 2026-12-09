# Switchboard documentation sources

This folder holds the user documentation for Switchboard as plain Markdown, ready to drop
into a static docs generator. It is written from the code, not from memory: every page
names the source files it was checked against in HTML comments such as
`<!-- source: internal/core/done.go:167-265 -->`, so you can re-verify a page when the code
changes.

The pages were verified against the code as of the import into this repository (v0.1.0),
which includes skills, the guarded project base, retention fixes, code blocks and
load-aware placement. Features that live on
unmerged branches or exist only as a design are marked `status: draft` in their front
matter and carry a "Coming soon" note.

These docs are also the specification for other clients (the Android app,
[on Google Play](https://play.google.com/store/apps/details?id=com.beyondrealitystudio.switchboard), must reach feature parity with the desktop app). Start with
[`reference/features.md`](reference/features.md) (the feature inventory, with stable IDs)
and [`reference/client-contract.md`](reference/client-contract.md) (what a client must
implement). How to keep all of this current: [`contributing/docs.md`](contributing/docs.md).

## Structure

The pages follow [Diátaxis](https://diataxis.fr/): each page answers one kind of need.

| Folder | Kind | What's in it |
|---|---|---|
| `index.md` | Landing page | What Switchboard is, where to go next |
| `getting-started/` | Tutorials | Install the server and app, first project, first chat |
| `concepts/` | Explanation | How Switchboard works and why: projects, agents, branches, containers, memory, security… |
| `how-to/` | How-to guides | Task recipes: providers, Git hosts, bootstrap scripts, machines, backups, updates… |
| `reference/` | Reference | Shortcuts, `swbctl`, REST API, agent tools, events, settings, data directory, environment, feature inventory, client contract, versions, the setup protocol |
| `contributing/` | Contributor guide | How to keep these docs and the inventory current; the dependencies and their cost |
| `troubleshooting.md`, `faq.md`, `glossary.md` | Reference | Fixes for common problems, short answers, terms |
| `assets/` | Images | Screenshots used by the pages |

Each folder has a `_category_.json` (Docusaurus reads it for the sidebar label and order;
other generators ignore it).

## Front matter

Every page starts with YAML front matter:

```yaml
---
title: Branches and the project base
description: How chats get their own branches, and how accepted work becomes sb/main.
sidebar_position: 2
tags: [concepts, git]
status: draft        # only on pages for features that aren't merged yet
---
```

- `title`, `description`: used by every generator for the page title and meta description.
- `sidebar_position`: Docusaurus ordering. For Starlight, map it to `sidebar.order`; for
  MkDocs, use the `nav` list below or the `awesome-pages` plugin.
- `tags`: Docusaurus and MkDocs Material (`tags` plugin) read them; Starlight ignores them.
- Some reference pages use Docusaurus admonitions (`:::note … :::`). Starlight reads the same
  syntax; for MkDocs, convert them to `!!! note` or add an admonition plugin that accepts it.
- `status: draft`: not a standard key. Show it with a banner (a Docusaurus theme swizzle, a
  Starlight `banner`, or an MkDocs Material admonition), or filter drafts out of a release
  build. Each draft page also has a `> Coming soon` quote at the top, so it reads right even
  without special handling.

## Plugging it into a generator

### Docusaurus

```sh
npx create-docusaurus@latest website classic
rm -rf website/docs && cp -r docs/site website/docs
```

In `docusaurus.config.js`:

```js
markdown: { mermaid: true, format: 'detect' },   // .md files parsed as CommonMark, not MDX
themes: ['@docusaurus/theme-mermaid'],
```

`format: 'detect'` keeps `.md` files out of the MDX parser. The pages already avoid bare
`{…}` and `<…>` outside code, so MDX also works.

### Starlight (Astro)

```sh
npm create astro@latest -- --template starlight
cp -r docs/site/* src/content/docs/
```

Add a mermaid integration (for example `astro-mermaid`) and map `sidebar_position` to
`sidebar: { order: N }` with a small script, or let Starlight sort by file name.

### MkDocs (Material)

```yaml
# mkdocs.yml
docs_dir: docs/site
theme: { name: material }
plugins: [search, tags]
markdown_extensions:
  - admonition
  - pymdownx.superfences:
      custom_fences:
        - { name: mermaid, class: mermaid, format: !!python/name:pymdownx.superfences.fence_code_format }
```

## Diagrams and images

- Diagrams are mermaid code blocks (` ```mermaid `). Every generator above renders them
  with the plugin noted.
- Images live in `assets/` and are referenced with relative paths (`../assets/x.png`).
  The originals of the attachment screenshots are in `docs/screenshots/`.
- Pages that still need a picture have an HTML comment
  `<!-- screenshot needed: what to capture -->`. Search for it to find them all.

## Upkeep

- When code changes, search for its file name in the `source:` comments to find the pages
  to re-check.
- When a draft feature merges, re-verify its page against the merged code, remove
  `status: draft` and the "Coming soon" note, and update the source comments.
- Follow [`contributing/docs.md`](contributing/docs.md) for the feature inventory.
