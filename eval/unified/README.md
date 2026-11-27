# Fuel unified Level 1 suite

Run conversations against a disposable, real account-mode fueld and the real Codex model. Python 3.10 or newer and the standard library are sufficient. Run from the repository root on a machine where fueld can listen and Codex can reach its provider. The offline self-test opens no sockets and starts no model.

```sh
python3 eval/unified/selftest.py
```

The runner creates one fresh account per scenario before starting fueld. Account-isolation testing also gets a separate empty probe account. It never resets or reuses an account. It uses public routes for every seed mutation. It reads account-local SQLite metadata, frozen plans and receipts in read-only mode. It never reads the accounts credential database.

For the supplied baseline binary, run the complete suite:

```sh
python3 eval/unified/run.py --fueld /home/johannes/work/fuel-gemini-eval/bin/fueld-consumer2 --run-dir eval/unified/runs/baseline-low --port 8896 --effort low
```

Run one scenario:

```sh
python3 eval/unified/run.py --fueld /home/johannes/work/fuel-gemini-eval/bin/fueld-consumer2 --run-dir eval/unified/runs/owner-question-low --port 8896 --scenarios owner-combined-question
```

Substitute the candidate binary in `--fueld`. An example candidate run after building a binary outside this sandbox:

```sh
python3 eval/unified/run.py --fueld eval/unified/fueld-candidate --run-dir eval/unified/runs/candidate-low --port 8897 --effort low --extra-config 'unified_chat_enabled = true' --baseline eval/unified/runs/baseline-low/report.json
```

Run a medium cohort for photos, pasted goals and mixed turns:

```sh
python3 eval/unified/run.py --fueld eval/unified/fueld-candidate --run-dir eval/unified/runs/candidate-medium --port 8897 --effort medium --extra-config 'unified_chat_enabled = true' --scenarios photo-no-caption photo-visible-background-foods photo-multiple-views-one-meal label-servings paste-valid-json paste-chat-transcript mixed-log-and-goal-question
```

This short diagnostic cohort is insufficient for a latency gate. Collect at least twenty independent turns per measured cohort on fresh accounts. Add distinct incident scenarios or use new run directories for independently reported runs; never replace an earlier failure with a rerun's result. Large pastes are a separate cohort with a sixty-second p90 limit. Low remains the default for text and photo.

A run directory must be new and under `eval/unified/`. It has mode 0700. The runner writes a test marker, isolated config, binary/config/suite/fixture hashes, sanitized journal, model-start events and reports. Config includes closed signup, account and consumer modes, optimized turn protocol, account-local debug capture, the Codex provider, and the throwaway Apple signing key by environment reference. Credentials stay in memory. No credentials appear in CLI arguments or report files. Server-owned account storage necessarily retains its own credential hashes. Numeric model usage counters are safe to report and are not authentication credentials.

SIGINT, SIGTERM, normal exit and exceptions stop the child instance. A hung shutdown is killed after a bounded wait. A process killed by SIGKILL cannot run a cleanup handler. The instance runs in a dedicated process group. Inspect and stop an abandoned test instance before reusing its port.

The default model is `gpt-6-astra`; `--model` overrides it. Defaults are `--codex-home /home/johannes/.codex-olli` and `--codex-bin /home/johannes/.local/bin/codex`. Those locations must already hold a working login and compatible Codex binary. The runner records the real binary hash and routes fueld through a generated pacing wrapper. It forwards `--version` without taking a model slot.

Use `--scenario-dir PATH` for another directory of version-1 JSON files. Use `--scenarios ID ID` or comma-separated IDs to select cases. Selection order is preserved. Without selection, the six owner cases run first, in decisions-point-10 order, then other cases by ID. Each additional config argument is one or more `key = JSON scalar` lines. Isolation paths, provider, credentials, model identity and the pacing wrapper cannot be overridden by extra config. Use the dedicated flags for their supported inputs.

## Pacing and time

The default lease is `/home/johannes/work/swarm/tmp/fuel-model-lease.json`. It is the one intentional shared file outside the run directory. Use the same `--lease` path for every L1/L2 runner using this login. Older scripts that do not participate must not run concurrently. The suite cannot control unrelated applications that bypass this lease.

The wrapper locks the lease with `flock`, keeps recent invocation timestamps, and admits at most three starts in every rolling sixty seconds, with at least twenty seconds between starts. `--pace` can increase this spacing; values below twenty cannot weaken it. Repair invocations take their own slots. Crashes after reservation conservatively consume the slot. A corrupt lease fails closed; it is never silently cleared. Do not delete or replace a lease while runners are active. Admission times measure actual Codex subprocess invocations, not the provider's later network request arrival.

Reads, deterministic button logs, explicit reverts, confirmation taps, card acceptance and replay use no slot unless the server incorrectly calls the model. Every unexpected call is counted. The instance also retains its own three-call-per-minute limiter. Journal `duration` measures the server transport span. `model_latency` subtracts measured shared-lease wait from this journal span; it still includes Codex startup and any internal server queue overhead. The server's `queue` and `oldest_wait` fields are retained, but oldest_wait is not falsely presented as this turn's own queue wait. Model process execution, upload and transcription cannot be fully separated from today's public entry response.

`end_to_end` starts immediately before sending a turn and ends when entry polling observes `done` or `failed`. It excludes state-read assertions. `latency_without_pacing` subtracts shared-lease wait. The reports retain unsuccessful samples, call counts, receipt execution counters when available, transport classes and state evidence. A first HTTP 200 is never enough to finish a turn. Every returned entry ID is polled. The baseline pending status is `pending_reconciliation`; unknown statuses fail closed.

Each scenario has an explicit UTC offset. All request timestamps and relative dates derive from that offset, not the host zone. Current fixtures use UTC and UTC-3. Scenario clocks fail if a run crosses that scenario's local midnight. The whole-day fixture sets an empty timezone-bearing goals document before posting its food. Confirmation and explicit revert bodies omit local_time because their current strict Go request decoders forbid it. They still get unique client IDs. Replay resends the complete original request, including its original client ID and timestamp.

## Scenario format and incident conversion

Copy the smallest relevant JSON case and fill in:

1. `version: 1`, a unique lowercase `id`, `category`, named `seed`, and `utc_offset`.
2. `needs: ["unified_chat_v1"]` for target goals-in-chat behavior absent on today's server. Do not add mode to target chat requests. Only the explicit build-60 compatibility case sends `mode: "goals"`.
3. Ordered `turns` with unique `id` and exactly one `send` or `action`.
4. The exact user text and checksum-pinned photo/audio fixture IDs in `send`. Preserve the incident's spelling. Add an absolute path and SHA-256 to `fixtures.json`; do not copy private media.
5. A nonempty `expect` for every step, with a durable state check. Missing and unknown expectations are errors. Send turns also need nonempty reply, numeric provenance and word-limit checks.
6. Accepted complete food names in `names`, exact quantities for deterministic operations, and explicit tolerances for estimates. Avoid matching reply words, punctuation or language.
7. A cohort when the default text/photo/goals/correction classification is insufficient.

Example:

```json
{
  "version": 1,
  "id": "incident-protein-change",
  "category": "goals",
  "seed": "adult-current-goals",
  "utc_offset": "+00:00",
  "needs": ["unified_chat_v1"],
  "turns": [
    {
      "id": "change",
      "send": {"text": "Raise protein to 150 g."},
      "expect": {
        "items": "unchanged",
        "goals": "unchanged",
        "goals_revision": "unchanged",
        "proposal": {"targets": [
          {"metric": "protein_g", "period": "day", "kind": "floor", "value": {"abs": 150}}
        ]},
        "reply": {
          "nonempty": true,
          "provenance": true,
          "max_words": 60,
          "number_sources": ["metadata.consumer.goal_proposal/1.document"]
        },
        "model_calls": 1
      }
    },
    {
      "id": "accept",
      "action": "accept_proposal",
      "from": "change",
      "expect": {
        "items": "unchanged",
        "goals_revision": "changed",
        "goals_targets": [
          {"metric": "protein_g", "period": "day", "kind": "floor", "value": {"abs": 150}}
        ],
        "other_targets": ["protein_g"],
        "model_calls": 0
      }
    }
  ]
}
```

Actions: `accept_proposal`, `accept_confirm`, `refuse_confirm`, `button_log`, `revert`, `replay`, `restart`, `read_state`, `put_goals` for compatibility/safety probes, and `isolation`. `from` binds a previous turn; no hardcoded object IDs are needed. `accept_proposal` sends `proposal_action: {proposal_id, action: "accept"}` to `/fuel/log`. A replacement text can include a previous turn's `from` to send proposal context. `Change it` itself is local navigation and is represented by the subsequent text turn.

Named seeds are in `seeds.NAMES`. Seeds use PUT goals, POST items/weights/workouts and PUT button preferences. A seed failure is an infrastructure error, never an expected baseline failure. The whole-day fixture is 31 evening items in multiple entries plus the noon sandwich. Its checks retain the sandwich, move every other food without changing its quantities or nutrients, compare exact totals on both days, count one model call, and restore the original day with undo.

Assertions support day counts, complete accepted names, portions, volumes, kcal, metric totals, unchanged days, goals by metric/period/workout condition/kind/value form, revisions, pending proposal documents, preservation of unrelated goals, workout/weight views, public account flags, private safety metadata, frozen-plan consumption, replay identity and restored seed state. `nothing_written` means no food, goals, weight, workout, safety/draft/proposal metadata or frozen-plan changes. Admitted turn history and normal response snapshots are expected durable writes and are not prohibited by that assertion.

By default every decimal number in a reply must be found in before-state or after-state day/goals views, typed numeric entry blocks, or durable frozen plans in the turn receipt. Raw model answers, free text, IDs and execution counters are not sources. A scenario can name additional stored paths with `reply.number_sources`, for example a frozen proposal or plan. Null stays unknown. The check uses a 0.11 tolerance and permits half-up rounding to an integer display (133.5 kcal can display as 134, but not 133 or 135); a scenario can specify `reply.tolerance`. Every number is checked, not just one matching total. Numeric food names use their stored names. Unicode decimal digits are normalized; unsupported numeric glyphs fail. Written-out quantities cannot be verified by this baseline numeric scan.

If `reply_provenance` exists, the baseline bag-of-values check is replaced by span checks against independent state reads. The adapter currently expects a list of `{start, end, reference, raw_value, unit, formatter_version, source_revision}`, with Python character offsets into joined text blocks. Today/yesterday totals and unambiguous absolute daily targets have built-in bindings. Other namespaces require explicit `reply.sources` mappings from reference keys to independently read state paths. Unknown layouts or bindings fail closed. The design does not yet freeze the wire layout or Unicode offset convention; confirm the adapter with the implementation before the release gate. A reported span must cover each numeric token, match its stored source, and use the current goals revision for target references.

Fallback strings are loaded from Go source at runner startup. The no-answer line, busy sentence and discovered timeout sentences are rejected. The fixed under-18 sentence is allowed only with `reply.allow_minor: true`. There are no reply-language, keyword or sentence-pattern assertions. Qualitative relevance and correct use of notes still need manual review. Structured goal prompts can exclude irrelevant missing-field enums with reply.forbidden_missing; the four setup scenarios reject a request to identify a food plan. A photo-only no_food outcome on a text-only request fails independently of wording. A nonempty question or confirmation block satisfies the nonempty reply property; its numeric quantities and local clock values are checked too.

## Reports and gate

`report.json`, `junit.xml` and standalone `report.html` contain scenario/turn outcomes, failed assertions, complete request text, reply text, response blocks, full before/after state reads, state diffs, scenario specifications, call counts, repair evidence and timing evidence. Account-isolation controls also retain the two cross-account entry responses and the peer day read. HTML escapes all untrusted text and loads no external assets. Failed turns stop dependent scenario steps, which are marked blocked. Later scenarios still run. Exit status is 0 only when every selected scenario passes, 1 for failed or skipped scenarios, and 2 for runner errors.

Missing features do not skip scenarios by default. Their product assertion failures become `expected_baseline_failure`. Transport failures, seed failures and missing state evidence remain ordinary failures. `--skip-unsupported` skips explicitly and never passes the gate. Expected failures remain JUnit failures. `--baseline report.json` lists newly failing IDs that previously passed; new IDs are listed separately. A later pass does not erase an earlier report.

Lead decisions override the older design: one structural repair is permitted by the product, the suite counts it, and the repair-rate target is below three percent. Individual scenario `model_calls` is a maximum, default two. A second call requires structural repair evidence from the receipt attempt count and the account-local protocol debug files. The debug suffix is written only by the executor structural validation loop. Two arbitrary calls do not pass. Successful repaired turns and scenarios report repaired_pass. Failed repair attempts, including a timeout before a second answer could be saved, count in the repair rate. An explicit maximum of one remains strict; zero-call actions remain zero. The 31-item move retains its exact one-call cost assertion. `model_calls_exact` is available for cases requiring exactly one or zero calls.

Release requires all mandatory L1 assertions, all ten live L2 UI flows, and deterministic protocol/Swift checks to pass on the same release candidate. Safety, provenance, duplicate-write and compatibility failures are zero-tolerance. Compact/4 must not slow ordinary food logging relative to compact/3. Excluding deliberate pacing, text p50 must be at most 12 seconds and p90 at most 20; photo p50 at most 20 and p90 at most 35. Large-paste p90 must be at most 60. At least twenty independent samples per latency cohort are required. Insufficient samples cannot pass. This L1 runner does not claim the external L2 or deterministic gates passed.

Coverage and offline limits:

- 72 implemented cases are listed in `inventory.json`; the six original owner sentences are first. Every expressible named design case has a scenario.
- The exact owner goals JSON and original 32-item numeric values were not supplied. `fixtures/owner-goals.json` and `fixtures/incident-items.json` are labeled reconstructions with fixed caller values. Their hashes and this limitation are in every report. Obtain original values before claiming exact incident reproduction.
- Five inventory cases need additional inputs or controls: voice-log needs real audio; expired-proposal needs an expiry seam or a day-long external test; invalid-reference, literal-digit-output and truthful-model-timeout need deterministic provider fault controls. The runner never pretends a fake model satisfies a live L1 case. Offline checks exercise invalid provenance and numeric output, and naturally occurring live timeouts remain reported failures.
- The pending-proposal metadata key and current Go response shapes were read from source. Future proposal-action HTTP statuses, welcome metadata/feed publication, compact/4 provenance layout and the whole-day target behavior could not be exercised here.
- `fixtures/responses.json` contains hand-written Go-shaped examples, not recorded live model output. The self-test injects a fake transport and prohibits socket construction. It proves runner mechanics and assertions, not model behavior or real server compatibility.


## Rejudge recorded evidence offline

```sh
python3 eval/unified/run.py --rejudge eval/unified/runs/baseline-full-1 --baseline eval/unified/runs/baseline-full-1/report.json
python3 eval/unified/selftest.py
```

Rejudging does not start fueld, call a transport or model, open a database, seed accounts, or verify media files. It reads the original sanitized report and account-local protocol debug file hashes, applies the current scenario expectations and assertions, and writes report.rejudged.json, report.rejudged.html and report.rejudged.junit.xml. Original reports stay unchanged. A nonzero exit status is expected while any gate fails. Source report, suite and current scenario hashes make this a separate judgment of the same observations, not a rerun. Fallback constants come from the original run's manifest.

Version 1 evidence reconstructs each turn from seed_state plus the complete top-level before/after values in state_diff. Each changed key uses that turn's saved before value, not the seed. Future live runs save full snapshots as well. No seed/state read is missing for the attempted baseline assertions except the original account-isolation control: its foreign-entry response, nonexistent-entry response and peer day were checked inline but never saved. That scenario is now incomplete, not a pass.

The original runner stopped scenarios after a failed assertion. Once an earlier harness failure clears, a never-run refusal, consumption or conflict step remains incomplete and lists the missing request, entry, state and call evidence. Rejudging cannot invent those observations. Incomplete scenarios remain outside the numerator of the supported pass rate and fail the release gate. An earlier still-failing turn keeps its downstream turns blocked.

Category summaries separate pass, repaired pass, expected baseline failure, fail and incomplete, and show repair rates over all observed model turns. The pass-rate denominator includes only scenarios without needs unified_chat_v1; its numerator includes both pass types. A supported denominator of zero displays n/a. Expected baseline failures are never release passes. Design notes on the 31-item move and build-60 inherited-energy validation preserve their existing regression gates: the unified feature flag does not promise either change.

TRIAGE.md records the baseline review, original evidence line references, product defects and evidence limits. triage-evidence.json contains a compact audit of every reviewed scenario, with journal and model-start line associations checked against all 86 recorded calls. The rejudge may expose a latent defect that the original first-failure assertion masked, including a false photo refusal after the repair limit is corrected.
