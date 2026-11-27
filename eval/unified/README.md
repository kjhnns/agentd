# Fuel unified Level 1 suite

Python 3.10 standard library only. Run from this repository. The offline self-test opens no sockets and starts no model:

```sh
TMPDIR=/tmp python3 eval/unified/selftest.py
python3 eval/unified/run.py --rejudge eval/unified/runs/baseline-full-1
```

Live runs require a machine that can start the real account-mode fueld and reach the model provider:

```sh
python3 eval/unified/run.py --fueld /absolute/path/to/fueld \
  --run-dir eval/unified/runs/candidate-low --port 8897 \
  --extra-config 'unified_chat_enabled = true'
```

Use `--scenarios ID ID`, `--scenario-dir PATH`, `--baseline PATH`, or `--effort medium` for cohorts. Keep low as the default. The six original owner sentences run first. Each scenario gets a fresh account created before startup. Seeds use public routes only. The exact original owner goals and item quantities were unavailable: the supplied fixture values are documented reconstructions, not recovered incident data.

## Verdicts and evidence

A scenario passes only with affirmative evidence. Verdicts are:

- `pass`: every executed assertion has the required evidence.
- `repaired_pass`: success with exactly one permitted structural repair in a turn. Two arbitrary calls never qualify. Every repair still enters the repair-rate numerator.
- `fail`: a demonstrated violation, including unsafe energy, unintended food changes, unexplained calls or incorrect provenance.
- `incomplete`: a fixture, executed step, compatible specification or required evidence is missing.
- `unverified`: the old server cannot supply C10 evidence, such as reply provenance or origin.
- `needs_review`: structural checks passed but the lead has not judged the scenario's semantic question.
- `expected_failure`: only a specifically identified assertion depending on a named, unadvertised capability. A step names dependencies explicitly, for example `"depends_on": {"proposal": "unified_chat_v1"}`. A general feature gap never converts safety or corruption failures to expected failures. It does not pass a gate.

Every case in `inventory.json.required_l1` counts, including cases absent from the selection or stored run. Only a waiver containing `case`, `reason`, `by: "lead"`, and `date` removes that requirement. The voice-log waiver is the lead's decision of 2026-11-27: “needs a transcription key; the production key must not be used for tests”.

Reports use features actually advertised by the instance for supported rates. Exit status is nonzero when required assertions, coverage, repair rate or latency gates fail or have insufficient samples. Text, photo and large-paste latency cohorts each need at least twenty samples. Text p50/p90 limits are 12/20 seconds, photo 20/35 seconds, and large-paste p90 60 seconds. Ordinary goal and correction turns count in the text gate as well as their diagnostic cohorts. Deliberate fault injections have a separate cohort. Measured pacing waits are subtracted. Failures and interrupted attempts remain in accounting. L2, deterministic checks, rollback and the compact/3 comparison remain separately required release evidence; L1 never claims those external gates passed.

## Human review

A scenario's `review` is one yes/no question. `review-sheet.json` collects that question, the exact reply text of every recorded step, and the structural verdict. Missing photos or execution evidence remain incomplete or unverified; a human cannot override a structural failure.

The lead copies the complete `binding` from the review sheet and records decisions in the run directory. The binding contains the original report SHA-256, the exact review question, and the ordered step IDs, server turn IDs and exact reply texts:

```json
{
  "owner-test": {
    "verdict": "pass",
    "by": "lead",
    "note": "The reply responds naturally to Test.",
    "binding": {
      "recording_sha256": "<copy the original recording hash from the sheet>",
      "question": "<copy the exact question>",
      "turns": [{"id": "ask", "turn_id": "<recorded turn_id>", "reply": "<exact reply text>"}]
    }
  }
}
```

Save this as `semantic-review.json` and run rejudge. Without a decision, or when any binding field differs, the scenario stays `needs_review`. Decisions cannot transfer to another recording, altered reply or changed question. A failed human review fails the scenario. Review questions cover the owner incidents, recall and relevance scenarios, and photos without independently supplied ground truth. The search beside `photos-src` and `eval-photos` found no ground-truth label files. The suite therefore does not invent food identities or portion bounds. `photo_truth` supports supplied identity aliases, total portion bounds and duplicate rejection when labels become available.

## C10 projections and independent assertions

Requests send `X-Fuel-Chat: unified_chat_v1`. The reader uses `turn_id`, `reply.text`, `reply.origin`, `goal_proposal` rows, normalized operations and immutable `fuel.turn.receipt/2` evidence. Full goal documents come from API state and creation/transition proposal snapshots, not ordinary receipt document fields. Later terminal cards resolve their document from recorded creation history; repeated acceptance does not require another snapshot. Null optional reply branches are legal. Optional `branch_dropped` issues are separate from structural repair issues.

Each reference span resolves independently from the before/after API state and the receipt sources named by the contract. There is no pooled-values fallback. Target references use the admission revision; weekly totals include Monday through today; unknown contributors stay unknown. Receipts, bindings and safety facts must agree with independent values, units and source states. New item references resolve against API items, including custom nutrients and water volume. Receipt day totals are compared with API reads. Plan totals are summed from the frozen plan items, with unknown contributors retained. C2 energy fractions use all metric factors, including seven for alcohol; custom units take precedence over ID suffixes. The formatter checks exact rounding, ranges, ISO dates, unknown `?`, raw input tokens, and Unicode scalar offsets against `references.json`. Only Nd/Nl/No in model branches and ask labels are prohibited. Lo letters and numeric data fields are permitted. The rendered text must preserve every literal part and reference of the selected branch.

Natural turns require a successful model-origin reply by default. A legitimate interface sentence is insufficient unless the scenario declares its outcome through `interface_outcomes`, `timeout`, `repair_issue`, `allow_minor`, or a required confirmation. Deterministic taps and explicit revert are checked by their action and effects; C9 revert rendering remains code-owned. A model invocation alone proves no reply origin. The receipt must identify the selected branch, its origin, its complete text, execution calls and repair issues. Wrapper events, receipt transport calls and journal attempts must match exactly. Zero-call controls cannot hide transport attempts. Unattributed calls anywhere in the run fail the gate. Repair must receive the configured full call allowance with at least five seconds left for commit. Quota counters are independently compared with receipt charges; repair adds no second charge, and welcome, replay, confirmation, acceptance and deterministic controls charge zero.

`nothing_written` compares domain food, goals, workout, weight, safety/draft/proposal metadata, plans, account and button state. It permits admission, receipt and onboarding bookkeeping. Food comparison retains every field, including all nutrients, caffeine, alcohol, custom metrics, levers, date/time and any version. Read-only raw food rows also detect changed version inputs. Hidden button preferences are read separately. The only excluded item presentation fields are `display`, `display_name`, `can_edit`, `can_delete`, `can_undo`, `actions`, and `check`. Button `score` and list ordering may change with time; pins, labels, hidden state, scale and other fields remain checked.

The inspector reads account-local metadata, receipts, food rows, button preferences and plans read-only. It reads only the selected account's numeric `usage` counters in accounts.sqlite, never credential or token tables. Stored receipt byte hashes and parsed values are compared independently from refreshed cards and safety-suppressed public replies. Whole-day moves require a confirmation with no prior domain writes, then zero-call acceptance and exact checks on both days. The weekly fixture uses three distinct days; Monday and Tuesday runs mark that fixture incomplete rather than falsely claiming three days of this week exist.

## Harness model controls

A step may declare either of these test-only wrapper controls:

```json
{"model_control": {"call": 1, "mode": "canned", "answer": "internal/fuel/turnproto/testdata/unified/answers/invalid-reference.json"}}
```

```json
{"model_control": {"call": 1, "mode": "hang", "seconds": 95}}
```

`call` is scoped to the step. Canned mode reads the actual prompt's context_id, substitutes only that transport identity in the fixture, writes the answer to Codex's `-o` file and emits a `turn.completed` usage event. It starts no model and takes no pacing slot. Later calls use the real model. A controlled attempt still counts as a server transport attempt. The wrapper pauses before the repair transport while the runner records domain state, proving nothing was written before repair. Hang mode lets the server's real deadline terminate the wrapper. Controls never modify product code.

`invalid-reference` and `literal-digit-output` require one permitted repair, the expected issue code and a successful model reply, or the exact failed-repair interface sentence if the repair is invalid too. `truthful-model-timeout` requires the exact timeout interface sentence, no normal writes and no repair. `expired-proposal` uses only C10's `goal_proposal_ttl`, with its minimum `1s`; the runner restarts with this scenario-specific setting and restores normal config afterwards. The first receipt proves the frozen lifetime even if the first public poll already sees an expired card.

## Isolation and shared pacing

The model login stays at `/home/johannes/.codex-olli`, in place. `--codex-home` must resolve to exactly that one allow-listed path. `/var/lib/fuel/codex`, `~/.codex` and all other paths are refused. Credentials are never copied: refreshing a copied login could invalidate the shared original.

Scenario configuration overrides allow only `goal_proposal_ttl`. Every child launch revalidates the effective login, wrapper, storage, listener and isolation settings. Each scenario records its effective configuration.

The fueld child's environment contains PATH, run-local HOME and TMPDIR, and the values referenced by the generated config. Its working directory is the run directory. Config, state and reports live under that directory, with restrictive permissions and closed signup. The Codex provider uses the allow-listed shared test home. Accepted risk: there is no filesystem sandbox around the child. Its OS identity can access paths outside the run directory. This is an explicit lead decision, not confinement claimed by TEST_INSTANCE.

All runners using the shared login must use the same lease file, normally `/home/johannes/work/swarm/tmp/fuel-model-lease.json`. The lease uses flock and CLOCK_BOOTTIME with a boot ID. It holds the lock from reservation until subprocess startup, retains crash reservations, spaces launches by at least twenty seconds and limits starts to three per rolling minute. A changed boot ID or legacy wall-clock lease waits a full minute. Corrupt leases fail closed. A runner cannot control programs that bypass the lease.

The wrapper registers its process identity and the model identity before waiting. Cleanup discovers all groups in the fueld session and separately registered wrapper/model groups, checks boot and process identities, signals them even after leader exit, waits for a bounded interval and escalates to SIGKILL. The self-test exercises ignoring children in separate groups and a separate model session. A SIGKILL of the runner itself cannot execute its cleanup handler.

## Rejudge and retained history

Rejudge reads sanitized reports and hashes current execution inputs; it starts no server/model, opens no database and never reseeds. It writes `report.rejudged.json`, `report.rejudged.html`, `report.rejudged.junit.xml` and the review sheet. The original report remains unchanged. Reports name both recording and judging suite hashes.

Seed, timezone and every execution step must be identical, including request fields that were removed, actions, `from`, documents, media, mode and model_control. Seed implementation and seed files, media bytes and canned-answer bytes must also match their recording hashes. Missing hashes or files cannot establish compatibility. Changed execution or input contents produces `incomplete` with `specification changed`. Rejudge can write reports in a separate writable run directory while the suite checkout is read-only. Expectations and review questions may become stricter without changing execution. Old reports missing the specification require a byte-identical scenario SHA-256 or a `recording-specifications.json` archive whose raw file hashes match the original report. For baseline-full-1, the archive was recovered with read-only `git show` from HEAD and 0b90d66 and all 72 recorded hashes were verified. Rejudge never invokes git or trusts unverified reconstructed inputs.

All live outcomes remain unmeasured in this sandbox. The offline tests establish assertion and runner behavior; they cannot establish real model quality, real transport latency, transcription quality, or a candidate server's implementation of C10.
