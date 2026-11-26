# Carve (`.crv`) — Google AI Mode, Gemini Web & generic Carve vaults

**Last verified:** 2026-11-24

## Overview

`internal/sources/carve.go` provides a shared, zero-dependency Carve (`.crv`) backend powering three first-class harnesses:

- **`ai-mode`** (`Google AI Mode`): `~/Documents/Notes/gorge/ai-mode/*.crv` (`DEJA_AIMODE_ROOT`)
- **`gemini-web`** (`Gemini Web`): `~/Documents/Notes/gorge/gemini/*.crv` (`DEJA_GEMINI_WEB_ROOT`)
- **`carve`** (`Carve`): any additional directories listed in `DEJA_CARVE_ROOTS` (deduplicated against `ai-mode` and `gemini-web`)

## Format layout

- Leading YAML frontmatter (`---yaml ... ---`) supplying `id`, `chat_id`, `title`, `generator`, `created_at`, `updated_at`, and `branched_from`.
- Attributed turn containers (`{#turn-... date="..."}\n::: turn [#N id="..."]`) holding nested `::: user`, `::: thoughts`, `::: model`, `::: sources`, and `::: media` blocks.
- Exact colon-length stack matching handles nested blockquotes (`::: >`) and admonitions inside `::: model`, while respecting fenced code blocks.
- `::: thoughts` is excluded by default (`DEJA_CARVE_THOUGHTS=1` to include); `::: sources` is included by default (`DEJA_CARVE_SOURCES=0` to exclude).
- `branched_from` maps to `model.KindFork` + `Parent` for native lineage and fork deduplication.
- Non-turn `.crv` documents under `DEJA_CARVE_ROOTS` fall back to `::: post` blocks or whole-document body text.
