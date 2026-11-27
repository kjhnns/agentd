# Unified chat golden fixtures

C10 in `docs/specs/2026-11-fuel-consumer.md` is the contract. These are synthetic wire
examples, not recorded model answers or production data. Do not enable the switch
merely because a decoder accepts them. Every JSON file is one complete value, with no
comments or wrapper metadata. The three `invalid-*` answers are valid JSON and valid
answer envelopes but deliberately fail C10 semantic validation.

Requests and feed values use the header `X-Fuel-Chat: unified_chat_v1`. Header data is
not part of the JSON. Feed files are individual entries, not the pagination envelope.
All timestamps are UTC; the move example's admitted calendar is UTC-03:00. ID strings
are opaque fixture identities. Goals revisions hash compact, recursively key-sorted
UTF-8 JSON document bytes. The source documents are in `receipts/goal-proposal.json`.

| File in answers/ | Pins |
| --- | --- |
| goal-question.json | Owner's exact “Can I adapt my goals here? What is my goal for kcal?”; no operation; target reference |
| small-talk.json | “Test”; empty operations and nullable unused branches |
| food-two-items.json | Grouped add; ten nutrient columns; no custom key when no active metrics; zero lever shorthand |
| photo-question.json | “Which of these should I eat?” with a menu image; frozen comparison, no food log |
| goal-facts.json | Exactly eleven fact keys; one performance aim, other ten slots null |
| propose-current.json | One protein replacement; invalid numeric fail is dropped, without repair |
| propose-template.json | Code-owned template from an already complete adult basis; no model energy arithmetic |
| propose-document.json | Complete strict provider document; notes contain digits and literal braces as DATA |
| clarification.json | Supplemental unordered goal clarification through ask.missing |
| accept-in-words.json | Verbal acceptance of the context's pending gp_protein |
| clear-goals.json | Clear request whose ok stays hidden until confirmation |
| move-day.json | Owner's exact whole-day correction, one sandwich exception, deferred count/date references |
| mixed.json | Atomic food add plus current-source proposal |
| invalid-digit.json | Must fail numeric_literal at /reply/ok |
| invalid-reference.json | Must fail ref_unknown at /reply/ok; target.secret is not supplied |
| data-fields-digits.json | Numeric food names/assumptions and literal braces are DATA, never scanned |
| optional-branches-null.json | All three optional branches null with a proposal; energy adjustment falls back to ok |
| optional-branches-dropped.json | Optional ref_syntax/ref_unknown/ref_unavailable branches drop without repair |
| unicode-letter.json | Chinese current message; Lo numeric letters in the reply are allowed |
| invalid-unicode-number.json | Nd, Nl and No examples in ok require numeric_literal repair |
| choice-reference.json | Ask label references resolve; only these labels enter display_fields |

Answer preconditions: goal question/current/mixed/clear use the receipt's current
goals document. Template has complete adult facts and no current document. Document
import has no current document. Food examples have no active custom metrics. The move
context pins a complete day of thirty-two items, `it_sandwich` version `v_sandwich`
(alias `i32`), and the other thirty-one foods; the model does not enumerate those foods.
It needs confirmation before any move. Photo-question has a current menu image.
“Test” and the goals question have no image. All fail branches change nothing normal.
The optional-null proposal has a complete adult basis with code floor 1800 kcal; its
900 kcal request is clamped, giving feed/adjusted-fallback.json. The optional-dropped
answer has no input.q99 and no target.secret; its input is Test. unicode-letter.json
answers the Chinese message “可以帮我吗？”. choice-reference.json has one existing
Banana, alias i1, amount 120 g, with the identity/version in the answer.

| File in feed/ | Pins |
| --- | --- |
| welcome.json | Exact fixed welcome, null input, interface origin |
| question.json | Resolved energy range, Unicode scalar span and pinned goals revision |
| food-undo.json | Current item block, materialized food defaults, name provenance, C9 undo |
| pending-confirmation.json | Only a code-owned confirm card; empty model text |
| proposal-pending.json | One changed protein row and two unchanged rows, raw and formatted values |
| proposal-accepted.json | Same original entry and rows after acceptance |
| proposal-superseded.json | Same card after replacement |
| proposal-expired.json | Same card after its configured expiry; examples use default goal_proposal_ttl=24h |
| proposal-expired-short-ttl.json | Separate proposal created at 15:00:08Z with goal_proposal_ttl=1s, expired at 15:00:09Z |
| proposal-conflicted.json | Same card after a base-revision conflict, not safety suppression |
| proposal-action.json | Supplemental zero-call acceptance response: interface origin, no new prose |
| processing.json | Supplemental 202 entry while the model runs |
| failed.json | Supplemental terminal structural failure and fixed interface sentence |
| timeout.json | Exact protocolTimeoutSentence with interface origin |
| timeout-saved.json | Exact protocolTimeoutSavedSentence after retaining minor evidence |
| busy.json | Exact protocolBusySentence with interface origin |
| fail-fallback.json | Null/dropped fail selects the exact fixed interface sentence |
| restricted-fallback.json | Null/dropped restricted selects goals.EnergySuspendedSentence |
| adjusted-fallback.json | Null adjusted selects ok; outcome stays adjusted and rows disclose the clamp |

`requests/proposal-accept.json` pins the card action body and stable retry client_id.
`requests/proposal-change.json` pins a normal text turn carrying proposal context and
an explicit phone offset. Change it itself makes no request.

`receipts/goal-proposal.json` pins receipt/2, empty food scope, retained base/committed
goals, the frozen proposed document, pending lifecycle event, one call and one quota
turn. Its invalid fail is null in stored branches; execution.issues records
branch_dropped with numeric_literal, while repair.status remains not_needed.
`receipts/food-repair.json` pins a successful structural repair, its initial issue,
two actual calls, one quota turn, normalized add/defaults, one touched day's totals
and changed items only. Bindings point into changes; display_fields is empty.
Its final answer is food-two-items.json; the
initial answer differs only by an invalid literal numeral in reply.ok. The repaired
call starts with eighty-seven seconds remaining and a forty-five-second allowance.
`receipts/small-talk.json` pins a small zero-operation receipt with goal revisions but
null documents, empty food scope and no proposal snapshots.
`receipts/optional-branches-dropped.json` pins all three optional reference failures in
execution.issues, sanitized null branches, one call and no repair.
`receipts/choice-reference.json` pins ask-label display_fields only and unchanged item
references frozen as small safety.facts, with no complete item snapshots.
Receipts use compact UTF-8 JSON plus a final newline. Size gates use compact JSON:
question about 2 KiB, three-item food log below 8 KiB, above 256 KiB is a defect.

`references.json` pins the closed reference patterns, variable domains, source-state
rules, null/unavailability distinctions, neutral fuel.format/1 and rounding examples.
Target references contain no period words; those words are model text, outside the
provenance span. Ranges use ASCII hyphen-minus, dates ISO, nulls/declined sex “?”.
Count/servings and age have no suffix; training minutes uses “ min”. Interface row
labels and fixed sentences stay English. Only reply branches and ask labels use Go's
unicode.IsNumber (Nd/Nl/No); DATA strings and Lo letters are not numeric violations.
Item aliases still serve references in replies/ask labels. There is no expansion or
alias dependency graph inside names, assumptions, document strings or other DATA.
For a parameterized pattern, only context-supplied keys are valid. Verify numbers
against independently read API state before/after, receipt days/changes, bindings and
safety.facts, not raw model text. Repeated occurrences have separate spans and one binding.

Terminal proposal feed files are later projections of the same entry. They do not
rewrite its receipt. The accepted card is not an instruction to replay its document.
The examples do not change C8 safety, C9 selection, or the suite's live release gates.
goal_proposal_ttl is the only expiry test control: Go duration, default 24h, minimum
1s. The main lifecycle examples use 24h; proposal-expired-short-ttl.json uses 1s.
Changing the config never extends a previously stored expires_at.
