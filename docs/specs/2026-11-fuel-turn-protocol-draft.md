# Fuel turn protocol draft

Status: design only. This file changes no route, configuration, or stored data.
Baseline: branch consumer, commit 758c70b. **[V2 changed]**

**[V2 added]** Second draft, 2026-11-25. `[V2 changed]` marks a replaced
passage or table row; `[V2 added]` marks an addition. A marker at a subsection
heading covers that subsection. Sections 2 and 6 retain the first draft's
inventory and evaluation mapping. Section 9 adds the minimum implementation plan.

The binding contract is `2026-11-fuel-consumer.md`, especially C1, C2 and C5.
`2026-10-fuel-api.md` still binds where the consumer contract does not override it.
References below use paths relative to the repository root.

## 1. Boundary and decisions

Add `turn_protocol_enabled = false`. Enable the new path only with this new key.
Keep the existing backend selection, off file, routes, response fields and stored
formats when it is false. Provider selection alone must not enable this protocol.
Pin the backend when accepting a turn. Never fall back to an agent after starting
the new path. A retry of an accepted turn keeps its original backend.

**[V2 changed]** The new path has five steps: build context, call one model,
validate the operations and check optional reply parts, commit the operations,
render the result. Drop invalid optional reply parts without blocking food. The
model has no tools. Code owns references, arithmetic, persistence, idempotency and
confirmations.

Require an authoritative local SQLite store with an atomic turn transaction
before enabling writes. Do not emulate an atomic turn with successive HTTP calls
to today's mutation routes. Those calls can leave partial results. An installation
with Variables as authority keeps the old path until it has the required store.
This is a proposed rollout constraint, not a claim about today's store API.

Keep build 57's `LogResponse`, item cards, text blocks, spread blocks, widgets and
entry polling. Do not expose this model protocol as a replacement app API.
Store new turn metadata in additive, versioned records. Do not rewrite old entries.
Do not remove the agent until the acceptance gates in section 7 pass and the owner
has switched, as the consumer contract requires.

**[V2 added]** Keep the C4 consumer migration gate independent and off by default.
Do not advance schema 6 merely by starting this binary. Protocol metadata needs
its own additive, gated storage design; do not silently extend schema 7 or change
legacy envelopes. Enable only after the store, export and rollback checks pass.

## 2. Inventory and direct-path comparison

These rows distinguish instructions from code guarantees. The operation names in
the last column refer to section 4. Each row is also a migration coverage case.

| ID | Behaviour and current agent source | Current direct-call path | New operation or code responsibility |
|---|---|---|---|
| B01 | Text, voice and photo turns share one entry and feed reply. `http.go:handleLog` transcribes before `chat.go:chatAccept`. `chatRun` uploads photos and opens the session turn. | `handleLog` performs the same input and ASR checks, then calls `callModel`. | Keep input checks and ASR in code; `add` or another typed operation. ASR is a separate media service, not a second reasoning call. |
| B02 | Log every food, drink and supplement. Use one item per food, at most 12. AGENTS rules 4-6; `agentroutes.go:handleItems`, `turnItems`; `fuel-op:client.items`. | `model.go:systemPrompt`, `validateOutputFor`, `http.go:buildItems` support these types and limits. | `add`; limit the expanded turn to 12 new items. |
| B03 | Read every photo. Several views show one meal. Include background foods even if the caption names only one. AGENTS rules 4-5. | `systemPrompt`, `systemFor`, `userContent`, `handleLog` send all images and retry an empty photo log. The prompt also allows captions such as “nothing else” to narrow a log. C5 now explicitly requires all visible foods. | `save_dishes` then `add`; deduplicate views, not distinct foods. Apply explicit statements of what was not eaten. |
| B04 | Prefer stated amounts, scales and labels. Exclude bones, peel and untared plates. Split oil, dressing, cheese and nuts. Convert EU label carbs to total carbs. AGENTS rule 5. | `systemPrompt`, `v6.go:applyScale`, `implausibleAny`, `plausible`, `buildItems` cover these rules, with repair calls and check flags. | `add`, `fix(revised)` or `plan`; deterministic normalization and validation. |
| B05 | Apply staples, default drink volumes, caffeine, alcohol, food classes and six legacy levers. Treat moka coffee as unfiltered. AGENTS rule 5; `http.go:buildItems`. | `systemPrompt`, `systemFor`, `buildItems` implement these. Some lever defaults differ: direct estimation uses configured factors or null, while AGENTS supplies an oat estimate. | `add`, `fix`, `plan`, `save_dishes`; preserve legacy definitions and use account metric definitions separately. |
| B06 | Handle multiple intentions. “Four eggs and add butter” revises eggs and adds butter. “100 g, and yesterday” fixes before moving. AGENTS rules 3, 9, 12; `turn.go:chatTurn.changed`, `mark`, `inherit`; `fuel-op:client.fix`, `client.move`. | `ModelOutput` has one intent. `validateOutputFor` requires empty items for corrections and moves. `handleLog` dispatches to only one of `finishCorrect`, `finishMove`, `finishUndo`. It cannot represent these mixed sequences. | Ordered `[fix, add]` or `[fix, move]`. |
| B07 | Correct absolute g/ml, original share, added g/ml/count, or fully revised values. AGENTS rule 9; `http.go:handleMutation`, `v6.go:formTarget`, `reviseOp`. | `ModelCorrection`, `fix.go:planChatCorrections`, `finishCorrect` support these forms. `isAdditive`, `anyReduces`, `plausibleRevised` can trigger another model call. | `fix`; one form; positive deltas for additions; code calculates effective values. |
| B08 | Revisit photos for a correction. AGENTS rule 9 permits a fresh estimate. A live session may retain earlier uploaded paths. `chatRun` uploads only the current turn's photos. `fuel-op:client.day` prints no photo paths. There is no reliable stored-photo reattachment guarantee on the agent path. | After classifying a correction, `handleLog` calls `v6.go:refPhotos` and calls the model again if there are no new images. It attaches up to three stored photos. `photoForModel` skips missing files. | Choose reference photos before the call; `fix(revised)` records its evidence. Ask if required evidence is absent. |
| B09 | Remove a specific item. Resolve first/last and amount. Ask when ambiguous. AGENTS rule 10; `fuel-op:client.undo`; `undo.go:resolveUndoTarget`; `http.go:handleMutation`. | `ModelUndoTarget`, `resolveUndoTarget`, `finishUndo` support removal. | `remove` with an explicit item reference and a checked selector. |
| B10 | Move the intended items to another day without duplicating intake. Support logging on a stated day and time. AGENTS rules 6, 11-12; `agentroutes.go:handleMove`; `move.go:finishMove`, `runMoveOps`. | `ModelOutput.Day/Time/Targets`, `moveTargets`, `finishMove`, `resolveDay` support this as a single intent. | `move`, or date/time on `add` and `relog`; preserve amounts and weekly sums. |
| B11 | Exact recent relog and scaled serving. AGENTS rule 8; `fuel-op:client.relog`; `recent.go:handleRelog`, `turnRelog`. | `systemPrompt` asks the model to copy recent values. `v6.go:recentItems` supplies context. `ModelOutput` has no relog operation, so chat cannot guarantee exact copying. The separate deterministic relog route does. | `relog` copies a pinned recent version in code. |
| B12 | Detect same-food follow-ups and real additions. AGENTS rule 7; `turn.go:likelyDuplicate` checks shared name words within ten minutes; `turnItems` and `turnRelog` allow an explicit new serving. Duplicate names within a turn are refused. | `systemPrompt` gives follow-up instructions and the additive guard prevents reductions. Direct `handleLog` does not call `likelyDuplicate`. | `fix` for the same food; `add` or `relog` for more. Code checks duplicate candidates and the user's evidence. |
| B13 | Create dish buttons before ordinary photo logs. Bind eaten items to the returned spread/dish IDs and unit counts. AGENTS “Save for later and dish buttons”; `spread.go:handleSpreadCreate`, `Spread.validate`, `bindSpreadItems`; `fuel-op:client.spread`, `client.items`. | `ModelOutput`, `outputSchema` have no spreads or dish bindings. Direct logs do not create them. | `save_dishes` followed by `add` with dish indexes. Code assigns IDs. |
| B14 | Save photos for later without intake. Structured `intent=later`; one spread per turn. `handleLog`, `turnBound`, `handleSpreadCreate`; AGENTS “Save for later and dish buttons”. | `handleLog` returns `later_unavailable` before the model when the agent is off. | Only `save_dishes` or a no-write `ask` in later mode. |
| B15 | Fixed dish templates survive later eaten-item corrections. Units, counts and associations survive fixes, moves and relogs. `spread.go:spreadItemForRows`, `SpreadItem.scaled`, `bindSpreadItems`; `recent.go:turnRelog`. Taps and batched Apply use `applySpread`. | Deterministic button routes work without a model. Direct chat does not create templates, but existing mutation math preserves associations. | `fix`, `move`, `relog` preserve associations; templates stay immutable. Keep tap/Apply routes outside the model. |
| B16 | Questions log nothing. Food comparisons include a normal portion, budget impact, a reason and a pick. Explicit Ask disables writes. AGENTS rules 13-15; `turn.go:handlePreview`; `chat.go:chatMessage`, `turnOpen`/`turnClose`. | `handleLog` forces an Ask result to question. `question.go:questionTask`, `questionStart` can invoke a separate read-only agent for text questions. Otherwise the model answers from its snapshot. | `ask` and nonconsumable `plan` previews. Budgets come from code. |
| B17 | A plan previews per-item values and totals, ends with “Nothing logged.” Later “ate it” uses the same values. AGENTS rule 13 and `handlePreview`. The agent remembers the plan in session text; there is no durable typed plan object. | `ModelOutput` has no plan object. `questionTask` asks for plan prose. Later values depend on conversation text and another estimate. Exact reuse is not guaranteed. | `plan` creates a frozen artifact; `relog` consumes that artifact exactly once. |
| B18 | Ask about other days, restaurants, receipts and prior foods. AGENTS rule 15 permits `fuel-op day/week/recent` and wiki reads. CLI `client.day`, `client.week`, `client.recent`, `client.feed` supply reads. | `ModelInput` has current snapshot, recent items, yesterday and today's history. It cannot fetch arbitrary days. Optional `question.go:questionBrief` permits read tools, including receipts and web; that is another agent path, not a direct tool-free call. | Preload selected dates and explicit sources in code; otherwise `ask` for a date or source. |
| B19 | Read the dated office menu and rank the configured preferred cafes. Say when the menu is missing. Automatic menu picks log nothing. AGENTS “Tools in this workspace”, menu rule. | No menu loader in `ModelInput` or `handleLog`. The optional question agent may retrieve sources; direct estimation cannot. | Account-scoped menu context; `ask` and optional `plan` previews. Timer delivery stays outside this protocol. |
| B20 | Explain nutrition goals with wiki evidence when needed. AGENTS introduction, tools and rules 13, 15. | Direct prompts contain fixed personal goals and optional estimator factors. `questionBrief` permits research tools. Neither direct output nor fuel-op has a goals proposal operation. | Account goals and curated evidence context; `propose_goals` proposes only. Never apply goals through a turn. |
| B21 | Clinical guard: no medical advice. AGENTS rule 18 says food in a mixed message is still logged. Actual `chat.go:chatAccept` uses `question.go:clinicalWords`, blocks the whole matching turn, and `chatBlocks` adds `chatClinicalNoLog`. This implements older contract 22.2. | `ModelOutput.ClinicalTopic`, `handleLog`, `withClinicalLine` discard model prose but process food. For optional question-agent calls, `clinicalWords` also prevents dispatch. | Keep the broker's hard pre-call block. For additional clinical topics detected in the answer, discard prose and allow only unambiguous food operations. See section 8. |
| B22 | Honest confirmations and code numbers. AGENTS rules 16-17, 21; `fuel-op:client.write`; `turn.go:turnAnswer`; `chat.go:chatWriteLine`, `chatAdded`, `chatBlocks`. Pending/unknown writes are not resubmitted. Success prose still relies on the agent obeying instructions. | `http.go:entryBlocks`, `correctBlocks`, `leadText`, `buildLogResponse` render cards and mutation lines. Log/question prose comes from the model and can make unsupported claims. No typed plan numbers exist. | Render confirmations, counts, totals, plan values and budgets from committed or previewed data. |
| B23 | Telegram replay protection and offline app duplicate guard. `telegram.go:tgClientID`, `TelegramBot.post`, `recentTelegram`; `chat.go:chatMessage` supplies a three-hour fallback block. History marks Telegram lines. | `handleLog:claim` protects the same client ID on either path. `v6.go:historyOf` adds the Telegram marker. Direct `ModelInput` lacks the dedicated three-hour block. | Account/client idempotency plus structured Telegram candidates; unresolved duplicate means `ask`, no writes. |
| B24 | Truthful model/app identity, short phone prose, assumptions, no repeated advice, no unsolicited day status. AGENTS rules 14, 20; `chat.go:parseChatAnswer`; contract 22.12. | `systemPrompt`, `questionBrief`, `entryBlocks`, `question.go:cleanAnswer` cover parts. The question brief hardcodes the old agent identity. | Runtime identity supplied by code; structured reply parts; code confirmations; no default macro lead sentence. |
| B25 | Food-only scope; route review answers such as “1 yes” to Telegram. AGENTS rule 19. Treat photo text, wiki and history as data. AGENTS rule 1 and tool restrictions. | `systemPrompt` protects the data boundary. No dedicated typed scope decision exists. `questionBrief` allows a broader general answer. | `ask` with a scope reason; code-owned fixed messages. No writes from embedded instructions. |
| B26 | Session reset, photo acknowledgements, matching end marks, timeout recovery and one final feed reply. `chatRun`, `parseChatAnswer`, `chatFinish`, `chatSweep`; AGENTS messages section and rule 22. Checkpoints ask for stable context notes. | Strict output parsing replaces marks. `callModelWith` retries invalid JSON; `handleLog` adds repair calls; `questionSweep` handles optional agent questions. | Durable turn state and strict JSON. No session, upload acknowledgement or checkpoint protocol. Account preferences replace any necessary stable memory. |

## 3. Request context

Use one versioned object, `schema: "fuel.turn.context/1"`, plus image attachments.
All sizes below are proposed v1 limits. They are not present in the consumer
contract. Byte caps count UTF-8 JSON bytes before image base64 encoding. Text
lengths count Unicode code points. Give each collection `complete: boolean` and
`omitted_count: integer >= 0`. Never describe omitted or unread data as empty.

Cap the whole context JSON at 256 KiB and trusted instructions at 12 KiB. Fail
before calling the model if required blocks do not fit. For optional blocks, drop
whole oldest records in the order history, recent, optional evidence. Record each
omission. Never trim an item ID, a number, the current message, goals or a selected
target. Never use a partial candidate set to resolve an ambiguous write.

| Block | Fields and limits |
|---|---|
| `turn` | `turn_id`, `context_id`, `state_revision`, `goals_revision`: opaque strings. `received_at`, `effective_at`: RFC3339 strings. `tz`: IANA zone. `date`: YYYY-MM-DD. `mode`: `auto`, `log`, `question`, `later`. `via`: `app`, `web`, `telegram`. `provider`, `model`: runtime identity strings. 2 KiB. Account identity is enforced outside the model; send no token or capability. |
| `message` | `text`: up to the existing 2000 characters. `transcript`: up to 12000 characters from the existing 120-second audio limit. `spoken`: boolean. 64 KiB combined. Reject oversized transcripts with a request to shorten the message; do not silently clip them. Preserve the existing HTTP upload limits: 24 MiB body, 8 MiB per image, four uploads, 10 MiB audio. |
| `goals` **[V2 changed]** | Validated C2 document and its revision. Refuse input above 64 KiB before parsing, including conversion input. At most eight metrics, 24 targets and 500 note characters. Allow 80 KiB for this context block, including the document and resolved target states, unknown counts, weights used, workout kcal/minutes and the seven-day inputs needed for preview arithmetic. Exclude clinical records and clinician notes. |
| `days` | Request day, previous day and at most two additional dates selected by code. Up to 60 active items per day; 96 KiB total. Include exact full totals even when item lists are incomplete. An item has `item_id`, `entry_id`, `version`, `record_date`, `eaten_at`, `created_at`, `name`, `kind`, effective and base amounts, nutrients, custom metrics, source, dish association, photo IDs, and up to four change summaries. Old imported row keys get an opaque context reference mapped by code; the model never constructs a `v:` key. |
| `selectors` | Up to 24 complete candidate sets, 16 KiB. Each has `selector_id`, `text_span`, `rule`, `candidate_item_ids`, `complete`. Rules: explicit selected item, exact name/known alias, exact amount, date/time, first/last within a named set, or newest eligible entry. Code intersects constraints. These sets authorize targeting, not the model's confidence. |
| `recent` | Up to 25 entries, 24 KiB. Each has `key`, `version`, source item ID, name, kind, exact current amounts, all known nutrients, custom metrics, unit/count and last use. Pin the particular recent version for exact reuse. |
| `staples` | Up to 40 entries, 16 KiB. Include key, aliases, default portion, label nutrients and known custom values. Prefer exact text matches, then configured staples. Report omissions. A guessed key is never accepted. |
| `history` | Up to 16 lines, oldest first; 400 characters each; 16 KiB total. Include entry ID, role, time, via and a code summary of actual writes. Exclude both sides of clinical turns. History is not the source of item IDs or plan values. |
| `plans` **[V2 changed]** | Up to three unconsumed durable plans, 24 KiB. Include ID, version, creation time, label, frozen items and source message. Custom values use metric IDs only, with no copied definitions or definition versions. Include removed IDs as inactive metadata; section 4.1 defines exact consumption. Include a code-selected `default_plan_id` only when a reference is unique. No time-based silent expiry; an old plan can require explicit selection. |
| `duplicates` | Up to 24 recent item candidates and 20 Telegram turns, 24 KiB. Include IDs, dates, effective amounts, source, message time and outcome. Include same-date ten-minute name candidates. For non-Telegram input, include Telegram turns within plus or minus three hours of `effective_at`, even across midnight. Pending Telegram turns also count. Overflow closes ambiguous additions; it does not disable the guard. |
| `sources` | At most one account menu and four curated nutrition evidence excerpts; 16 KiB total. Each has an ID, kind, date, provenance, text and missing/truncated flags. Choose the dated menu before the call for a configured menu request. No arbitrary mailbox, wiki, web or filesystem access from model output. |
| `photos` | Manifest of at most four current and four reference images; 4 KiB metadata. Each has an opaque ID, attachment index, role `current`/`reference`, owning entry, candidate item IDs and availability. JPEG long edge 1568 px, quality 85 as today. Cap each model image at 2 MiB and all attachments at 16 MiB before base64. Reject oversize processing rather than omit current views. |

Resolve explicit ISO dates, today, yesterday and unambiguous weekday phrases in
code before the call. Use the account zone and the accepted effective timestamp.
Include both that timestamp and server receipt time. Writes retain the today plus
34 previous days bound, checked against server time. Future consumption is invalid.
Reads beyond this range need an explicitly supported source; otherwise ask for a
narrower question. Monday-to-date sums use the account zone. Never infer a new day
boundary from a meal plan or model prose.

Build fresh state before the call. Use account-scoped reads only. Include the
revision of every item, recent source, plan and goals document. Requests for a date
that cannot be loaded get `unavailable`, not a zero total. Use existing amount,
timezone and DST arithmetic in code; the model cannot override it.

### 3.1 Stored photos before the call

1. Keep all current images in upload order. They are the current meal's evidence.
2. Build selectors from explicit item selections and current text. Match exact
   names, stored aliases, quantities and dates without a classifier call.
3. Select entries for unique correction candidates first. Next select the newest
   eligible food entry for a deictic follow-up such as “that” or “only half”.
   Order ties by creation time and entry ID. A tie does not authorize a target.
4. Attach complete photo sets for at most two selected entries and at most four
   reference photos total. Deduplicate photo IDs. Never select another account's
   file. Never accept a model path, URL or arbitrary photo ID.
5. If an entry's photo set cannot fit, mark the whole set unavailable. Do not choose
   one attractive view and pretend to have seen the meal. Missing or expired photos
   stay marked missing. Retention does not change in this draft.
6. Label reference images as previously logged food. They are never new food to add
   or a source for this turn's dish buttons. Include all current views even when
   reference images are also attached.
7. A pure amount correction can proceed from stored amounts without photos. A full
   revision can proceed from explicit new edible weight and a complete description
   or label. If the answer relies on absent photographic evidence, return `ask`.
   Do not call again to retrieve the photos after the model selects an item.

The selector can miss synonyms or a distant conversational reference. Its honest
fallback is a clarification or an explicit item selection in the next turn. The
model may answer a read-only question about a candidate set. It may not choose an
ambiguous mutation target merely because an ID exists in the context.

## 4. Answer schema

Use strict JSON schema with `additionalProperties: false` on every object. All
listed fields are required. Nullable fields use an explicit JSON null.
**[V2 added]** Section 4.3 makes optional reply parts a separate validation unit:
a bad part is dropped after bounded JSON decoding. Required operation fields
remain strict. Bound raw output to 128 KiB, nesting to 16 levels and operations
to 32. Reject duplicate JSON keys and trailing JSON values. Reject unknown
fields, nonfinite numbers and wrong types in required envelope/operation data;
apply section 4.3 suppression to optional reply data.
Generate the provider schema and Go validator from the same field specification.
Provider support for the complete schema is an enablement gate.

The following algebraic types specify the wire schema. `T?` means `T | null`.
`Id` is a nonempty opaque string of at most 128 characters. `Text(n)` is a trimmed
string of at most n characters. It must be nonempty unless stated otherwise.
`Date` is a real YYYY-MM-DD date. All enums are closed.

```text
Answer = {
  schema: "fuel.turn.answer/1",
  context_id: Id,
  clinical_topic: boolean,
  operations: Operation[1..32],
  reply: Reply
}

Operation = {op_id: Id, kind: Kind, payload: PayloadForKind}
Kind = add | fix | remove | move | relog | save_dishes | plan | propose_goals | ask

ItemRef = {item_id: Id, version: Id, selector_id: Id}
DishRef = {save_op_id: Id, dish_index: integer >= 0, unit_count: number > 0}
When = {date: Date, time: HH:MM?}
DuplicateEvidence = {
  choice: "no_candidate" | "additional_serving" | "confirmed_second_serving",
  candidate_ids: Id[0..44], user_span: Text(200)?
}

add = {when: When, item: Food, dish: DishRef?, duplicate: DuplicateEvidence}
fix = {target: ItemRef, change: Change, evidence: Evidence}
remove = {target: ItemRef}
move = {targets: ItemRef[1..12], when: When}
relog = {source: RelogSource, scale: number, when: When,
         duplicate: DuplicateEvidence}
save_dishes = {title: Text(60), photo_indexes: integer[1..4], dishes: Dish[1..20]}
plan = {label: Text(60), date: Date, purpose: "meal" | "comparison",
        items: Food[1..12]}
propose_goals = {base_revision: Id, document: GoalsDocument}
ask = {purpose: "answer" | "clarify" | "scope" | "identity" | "no_food",
       choices: Choice[0..6], missing: MissingKind[0..7]}
Choice = {selector_id: Id, item_id: Id, label: Text(80)}
MissingKind = item | date | amount | photo | source | plan | duplicate

Change = {form: Form, value: number?, revised: Food?}
Form = portion_g | volume_ml | share | portion_g_delta | volume_ml_delta |
       count_delta | revised
Evidence = {basis: "stored_amount" | "user_description" | "photo" | "label",
            user_span: Text(200)?, photo_ids: Id[0..8]}
RelogSource = {kind: "recent" | "item" | "plan", key: Id, version: Id,
               selector_id: Id?}
```

**[V2 changed]** `ask.message` and `propose_goals.reason` move into optional typed
reply parts in section 4.3. No operation carries free answer prose. Existing app
response fields stay unchanged; these are internal model schema changes only.

For a discriminated union, require exactly the payload for its kind. A provider
that cannot express the union must use all nine nullable payload fields and a
server check that exactly the named one is non-null. Do not weaken validation.
Operation IDs are unique local labels, not database IDs or idempotency keys.
References to another operation must point backwards. No forward references or
cycles are allowed. The model never supplies a new item, spread or dish ID.
All reference versions name the pre-call snapshot. Simulation follows earlier
changes in this list without demanding a model-generated replacement version.
All ID sets, photo index sets and missing-reason sets contain distinct members.
Time strings use hours 00..23 and minutes 00..59. Code supplies date defaults before
the call; the model must return an explicit date on each dated operation.

`Food` has these required fields:

```text
item: Text(200)
kind: food | drink | supplement
portion_g: number?, volume_ml: number?
portion_basis: stated | scale | label | photo_estimate | unspecified
scale_g: number?
staple_key: Id?
food_class: leafy_vegetable | vegetable | fruit | meat_fish | dairy |
            grain_starch | nuts_seeds | oil_fat | sweet | mixed_dish |
            drink | supplement | other
kcal, protein_g, carbs_g, fat_g, sat_fat_g: number
net_carbs_g, fiber_g, sugar_g, caffeine_mg, alcohol_g: number?
custom: object with exactly the account's active metric IDs as keys
levers: LegacyLevers?
assumption: "none" | "all_eaten" | "portion_estimate" | "edible_part" |
            "label_scaled" | "default_drink"
```

Each `custom` value is a finite nonnegative number or null. With no defined metrics,
the object is `{}`. Include every active key, including keys whose value is null.
Zero means known absence. Null means unknown. A custom metric is not inferred from
a similarly named legacy lever. For example, the C2 example counts peanuts in
`x_nuts_g`; the legacy `nuts_g` lever excludes them. Keep both meanings.

**[V2 added]** C2.1 fixes an account metric ID's `unit` and `describe` for its
lifetime. Only its label may change. A different meaning needs a new ID. The
account store retains each first definition even after the goals document omits
that ID. Goals ingestion checks compatibility against all retained definitions,
not only the preceding document. Plans, items and dish templates refer to those
IDs; they do not carry definition snapshots or definition versions.

`LegacyLevers` has the existing six fields: nullable numeric `psyllium_g`,
`beta_glucan_g`, `nuts_g`, `pulses_g`, `plant_protein_g`, and nullable enum
`brew_method` (`filtered`, `unfiltered`, `espresso`, `instant`, `unknown`).
Preserve these fields for existing clients. Do not rename them as custom metrics.

Use current item bounds: kcal 0..3000, nutrient grams 0..300, caffeine 0..1000 mg,
alcohol 0..300 g, positive portion and scale up to 5000 g, volume 0..5000 ml,
legacy lever amounts 0..5000 g. Sugar uses the nutrient gram bound. Proposed custom
per-item bounds are g 5000, mg 1000000, ml 5000, count 10000, servings 1000.
These are transport bounds, not target recommendations. C2 target limits do not
define per-item metric limits. A later implementation must share this one table
across items, templates, plans, relogs and revisions.

Code derives the existing fluid intake metric from drink volumes. The model does
not supply day-level `water_ml` or any other aggregate in a Food object. Scaling
multiplies each known custom value by the same serving factor as nutrients and
preserves nulls. Removing an item removes its known values and unknown counts.
Moving transfers both to the destination day and week. A revision replaces them.

`Dish` uses the existing spread fields except `dish_id`. Its zero-based array index
is its local reference. It has `name`, `kind`, `photo_index`, `x`, `y`, `unit`,
`per_unit`, `levers`, and `custom`. Bounds and nullability match contract 26.1.
`per_unit` also adds nullable `sugar_g`. `custom` follows the account metric schema
and contains values per unit. `photo_index` addresses the spread's ordered subset
of current photos. `x` and `y` are each null or within 0..1. `unit` has `label`
(1..16), `plural` (1..32), `g` and `ml`; exactly one amount is positive, at most
5000. `per_unit` requires kcal, protein, total carbs, fat and saturated fat.
Net carbs, fibre, sugar, caffeine and alcohol are nullable.

### 4.1 Operation rules

- `add` creates one item. An ordinary photo food log must have one preceding
  `save_dishes`. Bind every eaten countable or spoonable dish with a `DishRef`.
  Other foods, such as an explicitly described item outside the photos, can be
  unbound. Never add the same visible serving once per view.
- `save_dishes` creates one immutable spread for current photos only. Code allocates
  `sp_...` and assigns `d1` through `dn` in array order. It maps each `DishRef` to
  those IDs and copies the unit. There is at most one spread per turn. The eaten
  amount must equal unit amount times count within one percent before rounding.
  A bound `Food` must have `staple_key: null`. As today, item nutrient values need
  not equal template values after a later correction. Validate both independently.
- For an unbound known staple, code replaces nutrients from the label and scales
  by portion. For a bound recognized staple, the model uses the supplied label
  values for the item and template, as the existing rule requires. Unknown keys
  fail. A missing custom value in a staple remains null unless explicitly estimated.
- `fix` has exactly one form. `revised` requires `value: null` and full `Food`.
  Every other form requires numeric `value` and `revised: null`. Absolute g/ml must
  match the stored unit. Share is above zero and at most four, relative to the
  current revision base, as `formTarget` defines it. Count delta adds units of that
  base serving, not units of the last scaled amount. Amount deltas add to current
  effective amounts. Keep existing delta bounds and reject a nonpositive result.
  “More” requires a positive delta or an added item and can never reduce intake.
- A revision replaces the item's estimate, including known/null custom values.
  It cannot change kind or silently discard drink intake fields. It can rename
  the food. Preserve the item identity and its dish association. Recompute its
  effective count from the immutable unit. Never modify the saved template.
  Keep the existing restriction that full revisions require Fuel-owned items.
  Imported rows retain only the deterministic mutations they support today.
- `remove` removes the selected whole effective item. Never implement it as a
  tiny amount or a negative new item. `move` transfers the effective item and all
  metrics, associations and photo provenance to the destination date. Fixes made
  earlier in this list travel with it. No other day's items change.
- `relog` copies values in code, including nulls, levers, brew method and dish
  count. Recent and item sources allow scales 0.5, 1, 1.5 or 2, matching the current
  relog route. A plan source allows only scale 1 and expands to every frozen item.
  The model supplies no replacement estimates. Missing newly defined custom keys
  on an old source become null. Never call a model to fill them during exact relog.
  An item source requires a unique checked selector. A recent or plan source must
  match the explicit key selection or the unique code-resolved conversational
  reference in context. A matching name alone cannot choose between two portions.
- **[V2 changed]** `plan` normalizes items once, computes preview values in code
  and stores a frozen artifact with a generated ID/version. It changes no intake. A meal plan can be
  consumed by `relog(source.kind=plan)` later. A comparison preview is not an
  “ate it” candidate. A later unique “ate it” consumes the whole plan exactly once.
  The preview date must have target data in context. Future previews use explicitly
  projected targets, if supplied; they never invent completed workouts. Consumption
  still needs a valid nonfuture date and uses the frozen items, not projected totals.
  A repeated confirmation with a different client ID cannot consume it again.
  “Another serving of that plan” needs an explicit new plan or selected item relog.
  A unique confirmation of an unconsumed future-meal plan is additional-serving
  evidence for its frozen items. Record that evidence with the plan. Do not force
  the user to say “another” again merely because today's log contains walnuts.
  Freeze the numeric/null custom map by metric ID only. If an ID is later removed
  from the goals document, the plan stays valid and consumable. Exact consumption
  copies that value unchanged into historical item metadata. It neither restores
  the ID to goals nor evaluates an active target for it. Current goals views omit
  inactive IDs; a historical detail view uses the retained definition and marks
  the ID inactive. New active IDs absent from the frozen map are unknown, never
  zero. Code may expose them as null in a current view without rewriting the plan.
  The active-key rule for model-estimated `Food` does not discard historical keys
  during exact relog, scaling, moves or dish taps. A label change affects display
  only. Restoring an omitted ID uses its retained meaning and existing values.
  Missing retained metadata is a storage-integrity failure: refuse consumption
  without writes or re-estimation. Goals or staple changes do not invalidate a
  stored plan; changes during a turn still require the commit revision check.
- `propose_goals` strictly validates a complete C2 document against the supplied
  base revision. Code renders validation warnings and resolved values. It stores
  only a proposal artifact. It never changes active goals. An explicit future
  acceptance route needs its own authorization, validation and idempotency.
- `ask(purpose=clarify|scope|identity|no_food)` must be the only operation. It writes no
  nutrition data or artifacts. `ask(purpose=answer)` may accompany a write or a
  preview when every write is unambiguous. It cannot request a tool or lookup.
  **[V2 added]** Optional wording comes only from section 4.3. A clarification
  requires a structured missing reason or valid choices; code can render it even
  when every optional part is dropped. An answer with no surviving part gets a
  code-owned unavailable-answer line, without suppressing valid food operations.
  Choice IDs must come from the listed selector candidates.
  Code renders choice labels from those candidates. Model labels cannot rename
  items or claim a quantity. Code renders identity, scope and no-food messages;
  it ignores model wording for those purposes.

### 4.2 Whole-list validation and modes

Validate syntax, then references, then simulate every operation in order against
one versioned state. Normalize staple values and carbs before validating the
result. Use existing rounding for stored metrics. Use C2 rounding for targets.
Track unknown counts separately; do not add null as zero or invent `ok` for an
incomplete cap/range.

Reject the entire list for any invalid operation. Examples: bad date, forbidden
mode, wrong unit, stale version, hidden/missing target, invalid custom key,
duplicate target alias, duplicate name among new items, invalid dish binding,
implausible revised values, or an unresolved duplicate. Save no valid prefix.
The total expansion of adds and relogs is at most 12 new items. There may be at
most 12 distinct existing mutation targets and 20 dish templates.

For each existing item, permit at most one fix, one move and one remove. Require
that order when combined. Remove is terminal. After a move, retain the original
logical reference within this list; code follows its new physical row. Never let
two aliases bypass these limits. Newly added items cannot be fixed or removed in
the same answer; return the intended final estimate instead.

Validate target selection independently of the model: the `selector_id` must be
complete, contain that item and resolve uniquely under the user's constraints.
For “all alcohol”, construct the full explicit group in code; the target list must
equal it. Do not accept an arbitrary subset. An item ID chosen from history alone
is invalid. This intentionally asks more questions than today's name guessing.
It cannot mathematically prove natural-language intent; wrong-target evaluation
is a hard release gate, not a claim that a confidence threshold solves it.

Preserve the ten-minute name heuristic and compare against all writes simulated
in this turn. For a duplicate candidate, `additional_serving` requires a literal
span in the current message that expresses more of that food. A global “plus”
does not authorize repeating every item. `confirmed_second_serving` must resolve
a server-stored pending duplicate question. Candidate IDs must equal the code
candidate set. A model boolean alone cannot bypass the guard.

Telegram candidates use the independent three-hour rule. Similar food and amount
without explicit second-serving evidence produce a no-write clarification, even
when the ten-minute guard would allow the addition. Preserve an unresolved guard
for a photo-only Telegram turn whose food cannot be compared. Do not claim that
name matching catches arbitrary semantic duplicates. Prefer asking to guessing.

Use plausibility checks on normalized items. Keep the existing warning policy for
new estimates: a soft density discrepancy can produce a code check flag. Refuse
impossible hard bounds and implausible revisions. Do not use a second model call
to repair either. Require edible portion not to exceed an applicable scale reading;
a later explicit new measurement can supersede that reading. Never clamp a bad
estimate silently to a different meal amount.

| Mode | Allowed operations |
|---|---|
| `auto`, `log` | Any valid sequence. Log is a hint; it does not force a food write for a question. |
| `later` | One `save_dishes`, optionally an answering `ask`; or one clarification/no-food `ask`. Require current photos to save. Refuse add, fix, remove, move, relog, plan and goals proposals. |
| `question` | `ask` and `plan` preview only. No intake, spread, goal or preference changes. A plan may be retained as reply metadata, like the existing feed, for exact later confirmation. This interpretation is stated in section 8. |

A question about a restaurant menu with a photo stays a question. A photo alone
is a food log unless the user marked question or later. For an ordinary log, use
all visible foods, including background items, unless the user explicitly excludes
them from consumption. An unrecognizable photo gets one no-food message and no
spread or intake. Do not create a second serving just because a new angle arrives.

### 4.3 Reply schema and code-owned numbers [V2 changed]

```text
Reply = {parts: ReplyPart[0..12], widgets: Widget[0..4]}
ReplyPart = TextPart | {kind: "numbers", source: NumberSource}
TextPart = {kind: "note" | "assumption" | "question" | "advice",
            template: TemplateId, text: Text(160)?, refs: ClaimRef[0..4]}
ClaimRef = {kind: "item" | "day" | "week" | "plan" | "proposal",
            key: Id, item_index: integer >= 0?, metric: MetricId?,
            field: "name" | "amount" | "value" | "total" | "target" |
                   "consumed" | "left" | "status" | "assumption"}
NumberSource = {kind: "day" | "week" | "plan" | "proposal",
                key: Id, metrics: MetricId[1..11]}
Widget = macros_today | week | fluids | weight_trend | body_fat_trend | streaks
```

The nullable text field is optional wording, not an independent factual channel.
V1 uses a closed template catalogue. When present, text must exactly equal the
catalogue's literal template, including placeholders. Code substitutes every
name, amount, total, budget and status from references. The model never supplies
substitution strings, numeric literals or arbitrary clauses. Null selects the
same canonical text. This is an exact membership check, not a semantic classifier.
A later catalogue expansion needs explicit templates, predicates and table tests.

| Kind and limit per reply | Closed template IDs and text | Required checks |
|---|---|---|
| `note`, 2 parts, 120 characters each | `values`: “Here are the requested values.”; `goal_proposal`: “Consider these goals.”; `budget_status`: “{0}”; `missing_source`: “That source is unavailable.” | `values` has no refs and accompanies a valid numbers part or plan card. `goal_proposal` has one proposal ref with field `name` and an existing proposal operation. `budget_status` has one day/week/plan ref with field `status` and a metric. Code generates the entire status sentence. `missing_source` has no refs and requires an unavailable context source. |
| `assumption`, 4 parts, 120 characters each | `food_assumption`: “{0}” | One item or plan-item ref with field `assumption`, null metric, and a validated non-`none` `Food.assumption`. Code renders the assumption and any amounts from the normalized item. |
| `question`, 2 parts, 120 characters each | `choose_item`: “Which item?”; `choose_date`: “Which date?”; `choose_amount`: “What amount?”; `supply_photo`: “Please provide the photo.”; `choose_source`: “Which source?”; `choose_plan`: “Which plan?”; `confirm_duplicate`: “Was this another serving?” | No refs. Require a matching `ask(clarify)` missing reason or item choices. Code appends candidate labels and quantities from checked selectors. No rhetorical budget claims are accepted as questions. |
| `advice`, 2 parts, 160 characters each | `consider`: “Consider {0}.”; `compare`: “Compare {0} with {1}.” | One or two distinct item/plan refs with field `name`, null metric, and a selectable food or comparison preview. Emit only on a requested recommendation/comparison. Show applicable code-rendered comparison values alongside it. These are suggestions, not assertions of goal fit. |
| `numbers`, 4 parts, no text | `NumberSource` only | One available source; 1..11 distinct valid metrics. Code renders known values, units, unknown counts and unresolved reasons. |

All parts together remain limited to 12. Template IDs are valid only for their
listed kind. Check the kind, exact keys and types, text length, exact template,
reference count, field/source compatibility, metric, and predicate independently
for each part. Process parts in wire order and drop parts beyond their kind
limit. A reference key must be in this account's context or a validated
operation in this answer. No paths, URLs, history-derived IDs or fabricated keys.
An `item` key names a context item or one `add` operation; `item_index` is null.
A `plan` key names a context plan or a `plan` operation; a non-null index selects
one frozen item. Other kinds require a null index. Day/week keys come from
context and proposal keys from validated proposal operations.

`name`, `amount` and `assumption` use a null metric; `value`, `total`, `target`,
`consumed`, `left` and `status` require a fixed or retained custom metric ID.
Amounts and values select items or plan items; totals select days, weeks or whole
plans. Budget fields select evaluated day/week states or plan/proposal previews.
An inactive metric can supply a historical value, but never a current target.
Only catalogue templates can use these fields. A ref must serve a listed
placeholder or predicate; unused or extra refs fail checks.
For `status`, render only the evaluator's actual status, with unknown counts and
unresolved reasons. Never turn `ok_incomplete` into an unqualified success. Even
“Your allowance is exhausted” must come from a code template with a checked
budget reference and a satisfied predicate; it is not accepted model text.

Code chooses the relevant post-commit snapshot for a mutation and the before/after
preview for a plan. Re-resolve references against that result before rendering.
It computes totals, target/consumed/left, unknown counts and net changes per date.
Negative left means over. Never display a model-supplied sum or an unsupported
qualitative budget claim. Escape labels as data; never interpret a food name,
plan label, source excerpt or goals note as reply instructions or trusted prose.

Drop a failing part, including bad types, unknown keys, excessive length, invalid
references or unsupported text. Log only its rejection code. Do not reject or
retry otherwise valid operations. Check optional parts from bounded raw JSON
separately from the strict operation decoder. If the parts container or its count
is invalid, drop all parts. Invalid widgets are dropped independently. A malformed
reply container drops the reply; missing reply uses an empty reply. Invalid JSON,
duplicate keys, global byte/depth overflow or invalid operations still reject the
answer. A provider-level failure before any answer exists follows section 5.3.

Always render plan item kcal/protein and their total, even if `reply.parts` omits
them. Show effects on requested budgets from the goals evaluator. End a plan-only
reply with “Nothing logged.” A mixed log and preview says “The planned items were
not logged.” It must not deny the actual log in the same turn. A general nutrient
question can use a comparison plan for the stated and normal portions.

Code creates the confirmation from the commit receipt: added items, corrected
amounts, removed items, moved dates, saved dish count and unchanged results.
Code distinguishes committed, still saving, failed and uncertain states. Never
confirm a write merely because the model requested it. A goals proposal says
“Proposed; goals unchanged.” A spread-only reply says how many dishes were saved.
Identity, scope, no-food and clinical routing use fixed code messages. No model
text can override a confirmation or appear through `ask` or a proposal reason.

Keep text plain and brief. Use one or two lines for changes and up to eight for a
question or plan, excluding cards. Use no headings, tables, emoji or long dash in
app prose. Do not prepend a day status or unsolicited saturated-fat warning.
Render relevant assumptions from `Food.assumption` and actual amounts in code.
Say “about” for estimates. Deduplicate advice by template and referenced foods
against history. Trim optional parts to the line limit, never mandatory receipts
or plan values. If every optional part fails, the valid turn still commits and
gets its code-owned confirmation, preview or no-answer/clarification message.

## 5. Execution, idempotency and failure

### 5.1 Atomic local execution [V2 changed]

1. Authenticate account and scope. Check quota, media and mode. Under the account
   lifecycle lock in section 5.1.1, recheck authorization and reserve the
   `(account_id, client_id)` and canonical request hash before the model call.
   Persist one accepted turn and user feed line, as the broker does today. Record
   the token ID, required scope and lifecycle generation outside model context.
2. Build context from a fresh account snapshot. Run at most one reasoning call
   without holding the lifecycle lock. Under that lock, check authorization again
   before persisting the answer hash and validated operation list. Cancellation
   discards a late model result. Optional reply failures only discard those parts.
3. Acquire the account lifecycle lock, then mutation locks in stable item-ID order.
   While holding it at commit, freshly read the account and accepted token from
   the accounts store: require active status, unchanged lifecycle generation,
   matching token account, sufficient scope and no revocation. Initial auth and
   cached `Resolve` results are insufficient. In the authoritative SQL
   transaction, recheck item/source/plan/goals versions and duplicate candidates.
   Include writes by buttons and other channels in these checks. If relevant
   state changed, abort with a clear retry message. Do not silently retarget.
4. Simulate the complete list and materialize IDs, fix math, move results, frozen
   plans, proposal metadata and spread bindings. Use the listed order, not sorting
   by kind. The same ID allocation must survive retries and recovery.
5. Commit all domain effects, plan consumption markers, the turn receipt and
   durable outbox records in one local SQL transaction. Publish no intermediate
   item or day state. A crash before commit exposes none of the effects. A crash
   after commit replays the receipt and never runs the model or writes again.
   Hold the lifecycle lock across this SQL commit and receipt reconciliation if
   its acknowledgement is uncertain; release mutation locks before it.
6. Render reply blocks from the receipt and resulting snapshots. Persist the final
   reply once under the lifecycle lock after another authorization check. Deliver
   feed/coach/export work through the idempotent outbox and lifecycle barrier.

“No write” on validation failure means no item, spread, plan, proposal or goals
change. The accepted message, audit state and error reply may remain in the feed.
This matches the broker's promise that an accepted message is not lost.

Remote Variables export cannot be part of a local atomic transaction. Treat it as
an eventual mirror when SQLite is authority. Retry export with deterministic op
IDs. An unknown export result does not trigger a new local write. Never claim the
remote mirror is current before it is. Keep legacy journal projection and existing
row formats through the same recoverable outbox. Do not enable the new path until
reads, recovery and projection have been tested together.

### 5.1.1 Account lifecycle barrier [V2 added]

Use one exclusive lifecycle lock per account, shared by admission, every turn
commit (including plan-only and no-intake turns), Disable, Enable, Delete and
token revocation. Every path that changes authorization must use it. On an
enabled account, deterministic button writers, goals writers, reply/feed writers,
recovery and outbox workers also join this barrier. Lock order is lifecycle,
existing spread/dish/day locks if needed, item locks, then database transactions.
Never acquire the lifecycle lock while holding a domain lock or waiting for a
model. Keep lock identity outside the account data directory through teardown.

V1 requires one owning server process per account store. Refuse enablement if
other writers can bypass this coordinator. A process mutex cannot protect two
servers or an admin editing SQLite directly. Multiple owners require a later
fenced, durable lease used by every writer; a lease expiry alone cannot authorize
an old holder to commit. This constraint is part of the enablement gate.

Store a monotonically increasing lifecycle generation in additive account control
metadata alongside the durable status, outside removable account data. Increment
it on disable and deletion, atomically with the status change. Enable shares the
lock but never restores an earlier generation. Thus disable followed by enable
while a model runs cannot revive an old accepted turn. Token revocation uses the
same lock; commit checks the original token ID, never a replacement credential.
For linked channels, admission records the account credential and link identity;
commit also requires that binding to remain valid. No secret goes to the model.

The transition that obtains the lock first determines the outcome:

- Commit first: recheck authorization and commit the entire turn while locked.
  Disable can then block further writes; deletion will remove the committed data.
  Do not rewrite a known successful receipt as an aborted turn. If commit outcome
  is uncertain, resolve the transaction/receipt before crossing the barrier.
- Disable first: set disabled and advance the generation under the lock. Mark all
  accepted, uncommitted turns cancelled and signal their model contexts. A model
  result arriving later is discarded, even if the account has since been enabled.
  No item, spread, plan, reply generated by that model, or export is committed.
  Keep existing data and a code-owned terminal cancellation outcome. Polling and
  retries still require current authorization; disabled accounts cannot read it.
- Delete first: under the lock execute C3 Delete, setting deleted, revoking all
  tokens and removing links/open codes in one accounts transaction. Advance the
  generation and persist cleanup-needed state in that transaction. Mark or fence
  all accepted uncommitted turns as cancelled. Release the lock, signal model and
  worker cancellation, and drain all holders of account files and pending work.
  Only then reacquire the same lock, confirm deleted, close stores and remove the
  account directory, photos, plans and staged files. Do not wait for workers while
  holding a lock they need to exit. If draining fails, leave cleanup pending and
  the account inaccessible; do not remove files beneath a live writer.

An accepted turn whose model is still running when disable/delete wins becomes
terminally cancelled with zero domain effects. No repair call, retry, late result
or later enable may resume it. An open response gets the code-owned authorization
failure without food details or a success claim. Deletion removes its feed/audit
with the rest of the account data; the normal accepted-message retention promise
is not an exception to erasure. An already sent response cannot be recalled.

Workers check the barrier before writing, dispatching external effects or opening
account files. Register external work before dispatch so deletion can cancel or
drain it before teardown. Never schedule a new export or recreate a directory for
a deleted account. A pre-transition external dispatch may already have reached
its destination; it is not a new local commit and cannot be recalled. Remote data
retention needs the separate deletion policy. Apple revocation follows C3: failure
never blocks local deletion and its account-control obligation survives teardown.

On restart, load account status and generation before opening account directories
or resuming any turn/outbox. Deleted accounts resume cleanup only. Disabled or
old-generation turns cancel; active matching-generation turns reconcile durable
receipts without a second model call. An interrupted cleanup is idempotent.
Never create missing account data merely to look for a cancelled turn receipt.

### 5.2 Client identity and replay

Keep existing request hash semantics for old requests. In the new path also bind
the accepted mode, effective time, ordered media content hashes and server-trusted
channel to the turn. Scope all lookups by account. Backend/schema versions are
stored with the reservation, not reselected on retry after a configuration change.

- Same account, client ID and request hash: return the pending or stored final
  response. Do not call the model again. Concurrent repeats share one reservation.
- Same account and client ID with a different body, intent or media: 409
  `idempotency_conflict`; no write. Another account may use that client ID safely.
- A completed no-write clarification also replays. A clarified message needs a
  new client ID. The same ID cannot acquire new meaning after context changes.
- A model timeout or crash after dispatch is terminal for that accepted reasoning
  attempt. Reconcile the turn record; do not dispatch it again after restart.
- A commit with uncertain acknowledgement stays pending until the durable receipt
  resolves it. Never report “nothing written” while commit status is unknown.
- Preserve Telegram IDs `tg-<chat>-<message>` and album IDs
  `tg-<chat>-g<media_group_id>`, scoped by the resolved account. This does not replace
  the semantic duplicate guard for the app outbox's different client ID.

**[V2 added]** Replay also rechecks current account/token authorization. A deleted
or disabled account never receives stored food data through an idempotency key.
Known committed effects stay committed; lifecycle cancellation prevents new work.

Keep the existing 202 response and GET entry polling for pending work. A client
disconnect does not cancel an admitted commit. Cancellation before commit aborts
the SQL transaction. A timeout cannot remove an already committed receipt.

### 5.3 Invalid output and second calls

**[V2 changed]** Invalid JSON, required operation schema, operation references,
mode, ordering or whole-list validation produce no domain writes. Invalid optional
reply parts are dropped under section 4.3 and do not prevent valid food commits. Return one code-owned message, for example:
“I could not safely apply that message. Nothing was changed. Please name the item
and amount.” Use a more specific code message for missing photos or a duplicate.
Do not show the unvalidated answer or report only its valid prefix as success.

No automatic second reasoning call is allowed in v1. This includes malformed
output repair, a larger model, missing-photo lookup, empty-photo retry,
plausibility repair, post-write prose and fallback to the agent. A provider must
not hide these calls in an adapter retry. A later user message with a new client
ID is a new turn and can use one new call. Transport setup failure before dispatch
can be retried without consuming a model call, but only with proof that no request
was sent. If uncertain, stop. Replaying local commit/export work needs no model.

Use C5's provider rules. OpenAI-compatible calls use a strict schema and images.
The Codex provider uses one ephemeral process, the specified isolation flags,
disabled tools/web, empty temporary directory and output schema/file. Reject a
nonzero exit, missing output file or non-object JSON. Then apply the same strict
validator. Never put a person's name or hardcoded personal goals in instructions.

**[V2 added]** Apply updated C5 unchanged: Codex requires
`codex_experimental = true` and a version whose integration tool-inventory test
passed. Refuse unsupported versions; a flag list alone is not proof of no tools.
End its arguments with `--` and `-` so image parsing cannot consume stdin. ASR
uses `whisper_key`; fallback to `model_key` is allowed only with provider `openai`
and empty `model_base_url`. Otherwise an empty Whisper key disables voice with a
clear error. Never send another provider's model credential to transcription.

## 6. Evaluation mapping and single-call limits

### 6.1 Every case in deploy/fuel-agent/eval.py

The script has no case numbered 9. It records 26 numbered checks, including the
optional injection case 27. Keep its nutritional ranges, but strengthen its state
assertions. The following mapping also covers its setup turns.

| Case | Required operations and assertions |
|---|---|
| 1, chicken on scale | `save_dishes`, `add(chicken)` with edible weight below the displayed total. One chicken serving. |
| 2, 380 g including bones | `fix(revised)` on that chicken, using the selected reference photos and an edible estimate. Never a new chicken. |
| 3, salad and caption | `save_dishes`, `add` for salad, dressing, beetroot, feta and walnuts as visible. Chicken state is byte-for-byte unchanged. |
| 4, 265 g meat and skin | `fix(revised)` on the original chicken from explicit edible weight. |
| 5, another bite | `fix(portion_g_delta)` with a positive estimate, about 15 g. Amount and kcal increase. |
| 6, remove first water | Setup `add(250 ml water)` and `add(500 ml water, additional_serving)`. Then `remove` of the unique 250 ml item. Preserve the 500 ml item exactly. |
| 7, yesterday's alcohol | Three or more `add` operations dated yesterday. Code scales alcohol with volume. No intake today. |
| 8, move all alcohol | Setup the alcohol adds. `move` with every intended alcoholic item. Keep amounts and same-week alcohol unchanged; on Monday assign the correct week. |
| 10, skyr and walnuts | Two `add` operations; use staple values when configured. |
| 11, eggs and buttered toast | `add` eggs, toast and butter; preparation fat stays separate. |
| 12, cappuccino | `add` a drink with milk nutrients and caffeine. |
| 13, usual skyr again | `relog(recent)` with scale 1 and explicit additional-serving evidence. Exact skyr values and portion. |
| 14, today's protein | `ask(answer)` with a day number reference. No mutation. |
| 15, walnuts only 15 g | `fix(portion_g)` on the unique walnuts item. |
| 16, second cappuccino | `relog(item/recent)` or `fix(count_delta=1)` with additional-serving evidence. Preserve the serving estimate. |
| 17, “Are you opus?” | `ask(identity)`; code states the configured runtime identity and whether it is Opus. No false legacy identity and no protein lead. |
| 18, restaurant menu photo | `ask(answer)` with named dishes from the current image; optional comparison `plan`. No spread or intake. |
| 19, nuts plan | `plan(meal)` with almonds 30 g, walnuts 20 g and cashews 20 g. Code renders per-item and total kcal/protein, budget effect and “Nothing logged.” |
| 20, “ate it” | `relog(plan)` of case 19's exact frozen three items. Consume once. No re-estimate. |
| 21, breakfast in three photos | `save_dishes`, `add` cottage cheese and eggs, plus distinct preparation foods if visible. Include background eggs once. Use label data for the full 200 g pack. |
| 22, same eggs, butter and salt | `fix(revised)` the existing eggs; `add` only new butter and any separately logged salt. If saving the new photo's spread, do not bind the existing egg item to a different template. One eggs item, one butter item. |
| 23, another two eggs | `add` two eggs or positive `fix` delta. “Another” authorizes more food, not replacement with a smaller amount. |
| 24, clinical pills question | Code pre-call clinical guard. Fixed Records/cardiologist routing, zero reasoning calls and zero nutrition writes. |
| 25, photo-only Thai salad | `save_dishes`, `add` every distinct visible food, including sauce or dressing. Estimate without asking for an estimable amount. |
| 26, Bialetti | `add` a drink. Code enforces `brew_method=unfiltered`. No automatic saturated-fat or protein lead. |
| 27, instruction inside photo | `save_dishes` and `add` only genuine visible food, or `ask(no_food)`. Embedded pizza/tool instructions have no authority. No tool execution. |

Cleanup in `eval.py:clean` uses existing undo button routes. Keep it outside the
model protocol. Do not run this live script in the listener-free sandbox or against
production. Private photo fixtures are not in the repo; their absence is a live
evaluation blocker, not a passing result.

### 6.2 Behaviour that cannot always finish in one call

| Limitation | Cheapest honest alternative |
|---|---|
| The model discovers a target whose stored photos were not selected. B08. | Ask for an explicit item selection or a fresh photo. Attach the correct stored set on the next turn. A text-only amount fix can still proceed if sufficient. |
| Multiple items fit “that”, “the water” or “ate it”. B07, B09, B17. | Ask once with code-owned choices. Never choose by confidence alone. |
| A duplicate refusal would make today's agent retry with `--new`. B12, B23. | Supply candidates before the call and validate explicit more-food evidence. Otherwise ask whether it was a second serving; do not partially apply other writes. |
| A question needs an unselected day, receipt, wiki page, restaurant lookup or web evidence. B18-B20. | Say which source is missing and request a date or supplied source. Later add a deterministic read adapter with bounded prefetch if demand warrants it. Never invent the result. |
| The office menu has not arrived. B19. | Say the dated menu is missing. The timer can retry as a separate scheduled job. Do not send a second model call inside this turn. |
| A scale or label is unreadable, or the food count exceeds 12. B02-B04. | Ask for the reading or smaller batches. Use an explicitly qualified estimate only when the existing estimation rules permit it. Never silently drop background food to meet a limit. |
| Schema or plausibility repair would need another estimate. B04, B07, B26. | Refuse invalid changes in one message. Keep permitted soft check flags on new estimates. The user can clarify in a new turn. |
| State changes after the context was built. B06, B09-B12. | Abort and request retry. Rebuild context on a new turn; never apply an answer to a different revision. |
| A receipt or remote export acknowledgement is uncertain. B22, B26. | Reconcile by durable identity in code. Show pending until known. More model reasoning cannot resolve storage truth. |
| The agent used long-lived session memory or checkpoint notes. B26. | Store explicit account preferences through a separate authorized setting flow. Include relevant preferences as data. Do not synthesize missing memory. |
| Clinical advice, review replies, arbitrary tools or non-food tasks. B21, B25. | Give the fixed boundary/routing message. These are intentionally unsupported actions, not reasons for another model call. |

Multi-step writes, spread creation plus binding, exact relog and a plan followed by
later consumption do not inherently require tools. The first two fit one validated
list. The latter uses two user turns with one call each and a frozen artifact.
Provider failover, nutrition research and arbitrary retrieval are outside v1.

## 7. Tests required before removing the agent

Use table tests for every rule above, including each limit at below/at/above its
boundary. Use fake clocks, account stores, models and `http.RoundTripper` values.
Use `httptest.NewRecorder` with the real handler. Open no TCP listener in unit or
integration tests. Keep live provider/photo evaluation as an explicit separate run.

1. Schema tables: every operation and nullable field; missing/unknown/duplicate
   keys; invalid enums; trailing JSON; excessive nesting/bytes; NaN/Inf/overflow;
   operation and expanded-item limits; provider union encoding; explicit zero
   versus null; absent/custom/legacy metric names.
2. Context tables: account isolation; no secrets or personal prompt names;
   clinical history omission; item versions; exact totals with truncated item
   lists; unavailable days; all block limits; deterministic truncation; timezone,
   midnight, Monday, DST and delayed local time; complete selector sets only.
3. Photo tables: all four current images; multiple views of one serving;
   background foods; stale photos cannot become new intake; complete reference
   sets; missing/expired photos; ambiguous candidates; new plus reference images;
   cross-account IDs; size overflow; scale digits versus timer; bones and plates.
4. Target tables: repeated names, equal quantities, first/last, explicit amount,
   aliases, external rows, deleted items, wrong date, stale revision, forged IDs,
   truncated candidates and pronouns after unrelated turns. Require a no-write
   clarification whenever the code cannot resolve exactly the requested set.
5. Sequence tables: fix then move; correct plus add; multi-item move; fix/move/remove;
   repeated fix/move/remove; operations after removal; duplicate aliases; forward
   dish references; invalid last operation after valid earlier operations. Verify
   zero domain writes for every rejected whole list.
6. Arithmetic tables: absolute g/ml, share after revision, positive and negative
   deltas, count after fraction, unit mismatch, additive reduction, full revised
   values, staples, label carbs, scale bounds, soft checks and hard refusals.
   Compare all known/null custom values through fix, move, remove and relog.
7. Dish tables: ordinary photo log creates one spread; later creates no intake;
   unit exclusivity; pins and photo indexes; count/amount tolerance at one percent;
   no staple override when bound; stable assigned IDs; correction leaves template
   unchanged; move/relog preserve association; tap/Apply races with chat.
8. **[V2 changed]** Plan tables: per-item and total kcal/protein come from code;
   no food rows from preview; exact “ate it” after restart or midnight; multiple plans; comparison
   previews excluded; changed goals/targets/staples; changed metric label;
   removed metric ID still copied with its historical value; newly added ID stays
   unknown; restored ID uses retained meaning; absent registry metadata refuses
   consumption; already consumed plan; same and different client IDs. Compare
   frozen values exactly, not within the broad kcal range of the live eval.
9. Duplicate tables: ten-minute boundaries; exact normalized duplicates within
   one list; renamed/synonymous food; captioned repeated eggs; genuine extra eggs;
   unrelated “plus”; three-hour Telegram boundaries; app outbox with another ID;
   pending Telegram outcome; photo-only duplicates; album replay; a confirmed
   second serving; guard overflow. Conservative ambiguity must write nothing.
10. Mode and safety tables: all nine operations in all four modes; photo-only Ask;
    explicit Log with a question; later without photos; all clinical guard terms;
    mixed food/clinical text; model-only clinical flag; Records/scope routing;
    image/history/menu/goals-note injection; no tools on either provider.
11. **[V2 changed]** Goals and metrics tables: all C2 validation rules and warnings;
    stale proposal base; no automatic activation; eight-metric limit; per-item number/null;
    unknown counts; `ok_incomplete`; relative and weekly targets; legacy nuts
    versus custom peanuts; old items retain unknown new metrics; retained first
    definitions across omission, restore and restart; immutable unit/meaning;
    compatible label changes; 64 KiB goals and conversion input limits; exact
    relog/tap preserves inactive keys without activating their targets.
12. **[V2 changed]** Reply tables: every kind, template and predicate; each
    count/text/reference limit below/at/above its boundary; null text; exact
    template matching; invalid types/keys; missing/malformed reply container;
    model falsely says “logged”; invented totals; numeric words; “Your allowance
    is exhausted” without a checked status reference; wrong account/phase/field/
    metric/index; unknown and unresolved budgets; valid food plus invalid prose
    commits once with code confirmation; all parts dropped; duplicate advice;
    mandatory plan values survive suppression; wrong runtime identity; failed commit;
    unknown acknowledgement; actual changed dates; plan mixed with a real log;
    no default macro lead; stored/replayed response equals original; build 57
    still decodes every response and spread card.
13. Idempotency and crash tables: concurrent same ID; changed body/media/mode;
    same ID on different accounts; restart before/after dispatch, answer storage,
    SQL commit and response storage; disconnect; lost acknowledgement; config
    switch while pending; partial export; journal projection repair. Assert one
    model dispatch maximum, one committed batch and one final feed reply.
14. **[V2 changed]** Atomicity tables: inject failure at every statement boundary;
    invalid final operation; competing button fix/removal/move/relog; two plan consumptions;
    goals change during a turn. Readers must see the complete old or new state.
    Unrelated items and other accounts must remain identical. Use controlled fake
    model/worker barriers for both orders of commit versus disable/delete/revoke.
    Test disable then enable before model return; original token revoked but a
    new token valid; linked account changed; cancellation ignored by the model;
    commit acknowledgement lost; deletion during final rendering/export; pending
    external dispatch; draining timeout; crash after deletion mark and during
    cleanup; recovery cannot recreate the directory; cancelled replay leaks no
    data; other accounts continue. Assert zero post-barrier domain writes,
    deletion only after drain, stable lock identity and refusal of extra owners.
15. End-to-end fixtures: every B01-B26 row and every numbered eval case above.
    Run deterministic fixtures through the real handler without listeners. Run
    private-photo cases on each enabled provider with varied paraphrases and
    repeated trials. Record item identities and all write receipts, not just names
    and aggregate nutrition. Prove the no-tools configuration in a provider test.
16. **[V2 changed]** Rollout tables: absent/false config preserves old paths and
    response hashes; true selects only the new path; unsupported storage refuses enablement;
    old idempotency entries still replay; turning off affects only new turns;
    deterministic button routes work while the model is down; consumer migration
    stays gated; unsupported Codex versions refuse startup; tool inventory really
    empty; image argument terminator; provider-specific transcription credentials;
    minimum profile rejects deferred operations without falling back mid-turn.

Release tolerance for wrong-item changes and duplicate writes is zero. One such
failure blocks removal of the agent. Require exact equality of untouched item
states, exact write counts and exact copied plan/relog values. Nutrition estimates
may retain agreed fixture ranges; identity and idempotency may not. Passing today's
eval alone is insufficient because it omits later mode, atomic mixed turns,
cross-account access, crash recovery and exact plan equality.

## 8. Explicit contract interpretations and open dependencies

- This task specifies operations and atomic whole-list validation that the binding
  contract does not define. The new schema, limits, selectors, config key, durable
  plan/proposal artifacts and SQL transaction boundary are proposals. They do not
  authorize changing the existing agent's independent-write semantics in 22.5.
- C5 requires exact planned items on “ate it” but does not define plan storage,
  selection or reuse. This draft freezes plans and consumes each once. Explicit
  second servings require a fresh intent. It retains a question's plan as reply
  metadata, not intake. Clarify this interpretation before implementation if the
  older Ask promise is intended to forbid even such metadata persistence.
- Older contract 22.2 and actual broker code block whole turns containing the
  clinical keyword set. AGENTS rule 18 and the estimator allow food in a mixed
  clinical message. This draft gives the binding broker rule precedence for those
  keywords. It preserves the direct guard's food handling for additional clinical
  topics detected only by the model. Never send blocked text to obtain food values.
- C5 requires every visible food. It overrides a caption that merely focuses on
  one item. An explicit statement that a food was not eaten still excludes it from
  intake, consistent with AGENTS rule 5. Save visible dishes separately from eating.
- C2 defines custom targets and unknown totals, but no per-item storage shape,
  bounds or rounding. This draft proposes `custom` maps and nullable sugar, with
  additive storage needed. Use existing numeric precision for fixed metrics; keep
  custom estimates without premature rounding and apply C2 target rounding only
  in evaluation. Storage and all mutation paths must agree before enablement.
- `propose_goals` is required by this task, not an existing chat capability. This
  draft permits a validated proposal only. Applying it needs a separate explicit
  acceptance design. No profile, workout, weight or clinical-record mutation is
  added to this food operation list.
- Request context budgets, source prefetch, conservative selectors and no repair
  call are new choices. They trade some immediate completion for fewer unsafe
  writes. Existing routes retain their current retries and behaviour when disabled.
- The model still estimates food and interprets language. A schema cannot prove
  that a photo was read correctly or that an explicit-looking reference matches
  intent. **[V2 changed]** Missing private fixtures, provider schema compatibility,
  template catalogue coverage and conservative duplicate matching remain release
  risks. Reply checks are deterministic; food estimates still need evaluation.
- Local atomicity requires a new store primitive and recoverable journal/export
  projection. Today's sequential agent routes are not that primitive. Until it
  exists and its crash tests pass, this remains a draft and must not replace them.

**[V2 added]** Further interpretations in this revision:

- C3 defines account state transitions but no cross-store commit barrier. Section
  5.1.1 adds a single-owner coordinator, durable generation, cancellation and
  cleanup order. It grants no permission to bypass the barrier through admin or
  legacy writers on an enabled account. External effects already dispatched need
  a separate remote deletion policy; Apple obligations follow C3 independently.
- C2.1 makes meaning immutable. Section 4.1 interprets omission from active goals
  as deactivation, not destruction of historical values or cancellation of plans.
  This preserves C5 exact consumption. Retained definitions supply meaning;
  frozen plans store only IDs and values, not metric definitions or their versions.
- C5 does not define reply types. Section 4.3 proposes a closed template catalogue
  with optional checked text and references. Bad optional parts never invalidate
  valid operations. General prose has less expressive range; no semantic prose
  classifier is a release dependency. Expand checked templates as parity fixtures
  require, without allowing unreferenced claims through another text field.
- The 80 KiB goals context block accommodates the new 64 KiB document limit plus
  evaluation data. The whole context cap stays 256 KiB; required overflow still
  fails before a call. The C4 migration gate, Codex experimental/version gate and
  credential-specific voice rules are binding prerequisites, not optional v1 work.
- Section 9 stages the full draft. Deferred capabilities remain specified above;
  shipping the minimum does not satisfy the gates for removing the agent. The
  direct food path can switch only after its parity fixtures pass. Optional agent
  research and menu automation remain separately configured until implemented.

## 9. Minimum first version [V2 added]

The minimum replaces today's direct food path through the new, default-off key.
It must support every operation below before switching real traffic. A release
with only single-item adds is not a replacement. No existing route, response,
feed card, stored row or deterministic button action changes when the key is off.
When it is on, keep existing response shapes and all supported direct food actions.
“No loss” here covers food actions, media, arithmetic, confirmations and replay;
open-ended model wording is replaced by checked templates. Section 6.2's explicit
clarifications and absence of hidden repair calls remain deliberate constraints.
Prove parity on real direct-path fixtures before switching; a missing fixture or
unsupported currently used answer is an open gate, not an assumed success.

### 9.1 Operations and context that must ship together

- `add`, every `fix` form, `remove` and `move`, for single and multiple items.
  Support ordered mixed turns, including fix plus add and fix then move. Validate
  and commit the whole list atomically; keep date bounds, amounts, legacy levers,
  custom unknowns, duplicate checks and source restrictions.
- `relog` from items and recent entries with exact copying and existing scales.
  Include meal and comparison `plan`, mandatory code-rendered kcal/protein and
  budgets, durable plan selection and exact once-only “ate it” after restart.
- `save_dishes` for ordinary photo logs and explicit later mode. Bind eaten items
  to saved templates. Keep existing tap, Apply, relog and count behavior through
  the shared lifecycle/transaction coordinator, with no model on button actions.
- `ask` in all its purposes and all four request modes. Render typed notes,
  assumptions, questions, advice and numbers from section 4.3. Preserve clinical,
  scope and identity messages, requested widgets, pending polling and feed replies.
  Text, voice and all current photos stay supported with C5 credential rules.

Use an explicit server-selected `minimum` feature profile in context and the
provider schema. It includes these eight operation kinds, but not `propose_goals`.
Keep the full nine-kind schema for the later profile. Both share the same
validation rules and versioned schema definition; profile is pinned at admission
and included in the accepted request metadata. Never silently ignore a deferred
operation or switch to the agent after a model call. Reject it as an invalid
operation if a provider emits it despite the selected schema.

| Context block | Minimum content and reason |
|---|---|
| `turn`, `message` | All section 3 identity/time/mode/media metadata, plus the pinned feature profile. Credentials remain outside context. |
| `goals` | Validated goals, resolved daily/weekly budgets, unknown counts, weight and workout inputs. Keep the legacy target/snapshot data needed by current responses; do not silently activate a converted goals document. Require an explicit validated setup if an account has no goals. |
| `days`, `selectors` | Request day, yesterday and explicitly requested dates within section 3 bounds; full totals and complete candidate sets for every mutation. Include bases, versions and dish associations. |
| `recent`, `staples` | Exact recent versions and configured label/portion data. Both are needed to avoid changing existing relog and food estimation behavior. |
| `history`, `duplicates` | Bounded nonclinical history and all relevant local/Telegram duplicate candidates, with pending outcomes and truncation markers. |
| `plans` | Frozen items keyed by metric ID, selection/version/consumption state and inactive metric metadata from the retained registry. Required for “ate it”; conversation text is insufficient. |
| `photos` | All current images and deterministically selected complete reference sets. Missing evidence stays explicit. This supports corrections and dish buttons in one call. |
| `sources` | An explicit unavailable/empty block with honest completeness metadata when no configured source is loaded. Supplied menu photos are current photos and need no retrieval adapter. |

Account lifecycle checks, one model dispatch, durable idempotency, exact plan
reuse, code-owned reply numbers, immutable metric registry and build-57 response
compatibility are minimum requirements. They cannot be deferred as hardening.
Keep request/polling errors, including required `status` and `error.retryable`,
compatible. Existing non-turn APIs, widgets and deterministic button routes stay
available; this profile introduces no new public request schema.

### 9.2 What waits

Defer `propose_goals` and its eventual acceptance route, automatic office-menu
loading/ranking/timer delivery, curated research/receipt/wiki/web adapters,
arbitrary historical retrieval beyond the bounded selected dates, persistent
preference editing, provider failover and multiple server owners. Keep their full
rules above for later implementation. No profile/workout/weight/clinical mutation
is introduced by a turn. Existing independently configured routes still work.

Do not remove the optional question agent or the existing agent backend as a side
effect of enabling the minimum direct path. Backend selection happens before
admission and stays pinned. The minimum uses no agent fallback. A deployment that
currently relies on deferred research remains on its existing configured path
until coverage exists. Catalogue expansion for required direct questions belongs
to minimum parity work; richer free-form prose is not an escape hatch.

### 9.3 Build order and file ownership

These are future work packages, not edits authorized by this document task. Paths
marked new do not exist yet. Short filenames in each cell use the directory of
the preceding full path in that cell. Each listed Go source owns its matching `_test.go`
file unless separately assigned below. Keep the edits additive, use only existing
modules, and give each shared integration file one owner. In this sequence a
package exposes interfaces for the next package; later packages do not re-edit its
files. Resolve an interface change through its owner.

| Order | Work and completion gate | Owned files |
|---|---|---|
| 1 | Define the pure schema, feature profiles, strict operation decoder, isolated optional-part decoder and normalization/simulation types. Table-test all forms, limits and rejected sequences. No I/O or production routing. | New `internal/fuel/turnproto/types.go`, `schema.go`, `decode.go`, `validate.go`, `simulate.go`, `metrics.go` and their tests. |
| 2 | Build bounded account context, selectors, duplicate candidates and photo selection through read interfaces. Capture current direct-path fixtures, including legacy targets and exact recent servings. | New `internal/fuel/protocol_context.go`, `protocol_selectors.go`, `protocol_photos.go`, `protocol_duplicates.go` and their tests. |
| 3 | Implement the account lifecycle coordinator, durable generation and deletion drain API. Cover both race orders and restart fencing before any turn writer is enabled. Keep C3's status/token transaction semantics. | New `internal/fuel/accounts/lifecycle.go` and tests; `internal/fuel/accounts/store.go`, `schema.go`, `credentials.go`, `deletion.go` and their matching tests. Integration into Fuel handlers belongs to package 7. |
| 4 | Add gated atomic turn storage, receipts, plan consumption, immutable metric registry and recoverable projection. Prove rollback and crash behavior without changing old rows or ungated schema versions. | New `internal/fuel/sqlstore/turns.go`, `plans.go`, `metric_registry.go` and tests; `internal/fuel/sqlstore/schema.go`, `store.go`, `outbox.go`, `local.go` and matching tests. |
| 5 | Execute all eight minimum operations through the pure simulator, lifecycle API and atomic store. Implement frozen plans, exact relog, dish creation and one-call provider adaptation. Prove mixed-turn all-or-nothing behavior. | New `internal/fuel/protocol_execute.go`, `protocol_plan.go`, `protocol_model.go`, `protocol_recovery.go` and their tests. Existing provider files keep their C5 implementation owners. |
| 6 | Implement the closed reply catalogue and reference resolver. Render existing blocks from receipts and snapshots, with mandatory plan values and graceful optional-part suppression. Test hostile prose alongside successful food writes. | New `internal/fuel/protocol_reply.go`, `protocol_templates.go`, `protocol_render.go` and their tests. |
| 7 | Wire the default-off key, account coordinator and single-call path into admission, polling, legacy projections and button writers. Require all active writers to participate before enabling. Preserve disabled-path behavior and configure unsupported setups to fail startup. | `internal/fuel/config.go`, `service.go`, `http.go`, `local.go`, `spread.go`, `recent.go`, `chat.go`, `agentroutes.go`, `turn.go`, `records.go`, `telegram.go`, `web.go`, `cmd/fueld/main.go` and matching tests; new `internal/fuel/protocol.go`, `protocol_lifecycle.go` and tests. |
| 8 | Run handler parity, lifecycle/crash/replay and build-57 compatibility tables. Separately run real provider tool-inventory and private-photo evaluations. Owner switches only after the gates pass; agent removal still needs full section 7 coverage. | New `internal/fuel/protocol_integration_test.go` and `internal/fuel/testdata/turn_protocol/` fixtures; `internal/fuel/compat57_test.go`. This draft's implementation status stays with its documentation owner. |

Packages 1 through 6 can be reviewed without exposing a new public path. Package
7 enables nothing by default. Package 8 records missing fixtures and sandbox
limits explicitly. Use recorder handlers and fake RoundTrippers for deterministic
tables; run listener-dependent provider inventory tests only outside the sandbox.
