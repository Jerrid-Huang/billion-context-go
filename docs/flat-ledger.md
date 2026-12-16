# Flat unit ledger

The Go proxy stores compression as one table: a unit-hash sequence maps to one
summary. There is no scope, no block tree and no per-session numbering in the
database; `bNN` is computed per downstream request.

## Table

```sql
CREATE TABLE summary_blocks (
    block_id       bytea   PRIMARY KEY,  -- H(summary || last_hash), content identity
    units          bytea[] NOT NULL,     -- unit hashes, WITHOUT the last element
    last_id        bytea   NOT NULL,     -- the last element, stored separately
    loose_units    bytea[],              -- the same, in loose space (0018)
    loose_last     bytea,                -- loose identity of last_id
    summary_hash   bytea   NOT NULL,     -- hash of the summary text
    summary        text    NOT NULL,
    summary_tokens integer NOT NULL DEFAULT 0,
    alive          boolean NOT NULL DEFAULT true
);
CREATE UNIQUE INDEX idx_summary_blocks_last_id ON summary_blocks (last_id);
CREATE INDEX idx_summary_blocks_loose_last ON summary_blocks (loose_last);
```

A unit is one wire message, or a tool call together with the results that answer
it. A reasoning message is its own unit; thinking is never bundled with the
tool call that follows it. **Every hash in the engine is per unit.** The rendered view carries exactly
one hash per element - the unit hash for a unit, the block id for a summary -
and never one hash per wire message: a tool pair is two messages but one unit,
so a fold sequence must contain it once. `units` may hold either a unit hash or
another block's id (nested fold). Every `last_hash` is unique across the whole
table, so a compress that ends on an already-used hash is rejected with the
reason instead of overwriting.

When a tool unit's original assistant turn carried reasoning, the view renders
an empty thinking message before its tool call. The real reasoning is a separate
unit and may be folded away; the empty placeholder is what keeps the tool call
valid on every wire protocol (for example DeepSeek chat completions requires
`reasoning_content` on every assistant message with `tool_calls`).

A block's id is `H(summary || last_hash)`: the ending alone already
disambiguates the row, and folding the summary in means re-compressing the same
range under a different summary would be a different block (the unique ending
still refuses it). Rows written before this rule keep their stored id; ids are
opaque and are never recomputed.

A killed row keeps its `units`, `last_hash` and id - matching ignores `alive`, so
a stored parent can still match through the id - but its summary is cleared:
nothing can fold a dead block again, so the text is dead weight. Parents are
never rewritten; a parent that keeps matching keeps folding, one that does not
simply stays unrendered.

## Matching

`internal/flatledger` walks the input left to right. For each hash it looks for a
row ending there; on a hit it matches the row's units against the rendered suffix,
walking backwards. A mismatch is recoverable only when the output element is a
nested block: that block is expanded and its whole sequence must be consumed.
The consumed suffix is replaced by the row's id. A row whose last hash has no
match is left raw, so failures degrade to "less compression", never to wrong
content.

Matching ignores `alive`. A dead row is still a candidate, which keeps its
parents matching; after the pass the render expands every dead block, so a
deleted fold reappears inline.

### Loose identity

The same turn does not always arrive as the same bytes: a client that switches
wire protocol re-renders its history, so one lane leaves tool-call markup
(`<|DSML| ...>`) in an assistant text that another lane parsed away, and lanes
disagree about spaces, tabs, newlines and the Unicode spaces different encoders
emit for the same layout. `unit.Hash` therefore hashes a loose form of the text:
tool-call markup is dropped and every whitespace rune is removed, decoded as
UTF-8 so U+00A0, U+3000 and U+2028 fall with the ASCII ones (a byte that is not
valid UTF-8 is kept, so a non-UTF-8 payload still hashes deterministically).
`unit.LooseHash` is the same value under its old name.

The rows still store both sequences and the matcher still tries the exact one
before `byLooseLast`, but with the two identities equal the loose pass is the
same walk: the split is kept because the storage format and the rescue log stay
as they were. A fold that only held in loose space is counted and logged
(`[units] loose rescue units=N`), and a divergence line says whether it was
`kept` or `broken`. Rows written before this identity change hold hashes the
current renderer no longer produces: the ledger was rebuilt from live traffic
rather than migrated.

## Tool semantics (per downstream request)

| call | effect |
|---|---|
| `compress` | fold a visible range bounded by `mNNNNN` units or `bNN` summaries; folding the newest visible element is rejected |
| `decompress bN` | append the block's source units at the end of this request; ledger unchanged |
| `delete bN` | mark `alive=false`, clear the summary, re-match; the units are inline again and the ending stays reserved |

Refs `mNNNNN` number visible units; `bNN` numbers visible blocks. Both are
recomputed for every downstream request and are never stored. Either kind is a
legal `compress` endpoint: a summary inside, or bounding, the range becomes a
nested element of the new row. A parent whose last element is a child block id
matches through `foldTail`, so nesting works at both ends.

Every call in one round resolves against the same view snapshot and the session
re-renders once at the end, so a compress cannot renumber the ranges that follow
it in the same call.

## Proxy loop

The model surface is four tools: `compress`, `decompress`, `delete`,
`search_context`. An intercepted call never becomes a `tool_use` /
`tool_result` pair in the upstream conversation: the round is dropped, the
ledger is mutated, and the next request is a fresh render of the same source.
Failures and read results the model must see (search hits, a file receipt) are
appended to the tail note of the next request instead. A round that applied
nothing for three consecutive requests fails the turn; a conversation that is
being folded by a background job answers `beingCompressed` (503 + Retry-After)
until the job finishes.

## Engine

The flat ledger is the only engine. The legacy forest engine, its
BILI_ENGINE / BILI_SEED_FLAT switches, the seed path and the bili-migrate
importer are removed; the proxy always reads and writes summary_blocks.
Migration 0015 already dropped the forest tables, so an existing database
keeps its schema_version history and needs no further cutover step.
