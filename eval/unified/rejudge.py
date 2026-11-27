"""Rejudge saved observations without a transport, process, or database connection."""
import copy
import datetime as dt
import json
from pathlib import Path

import assertions as checks
import report as reports
import run


class MissingEvidence(Exception):
    pass


def reconstruct(record, previous):
    if record.get('state_error'):
        raise MissingEvidence('after-state snapshot: ' + record['state_error'])
    if record.get('state_before') is not None and record.get('state_after') is not None:
        return record['state_before'], record['state_after']
    if previous is None or 'state_diff' not in record:
        raise MissingEvidence('before-state and after-state snapshots, or seed_state plus state_diff')
    # Version 1 saves every changed top-level key, including both complete values.
    before, after = copy.deepcopy(previous), copy.deepcopy(previous)
    for key, change in record['state_diff'].items():
        if not isinstance(change, dict) or not {'before', 'after'} <= change.keys():
            raise MissingEvidence('state_diff before/after for ' + key)
        before[key], after[key] = change['before'], change['after']
    return before, after


def rejudge(directory, scenario_dir=None, baseline=None):
    directory = Path(directory).resolve()
    checks.require(run.HERE in directory.parents, 'rejudge directory must be under eval/unified/')
    source = directory/'report.json'
    result = json.loads(source.read_text())
    checks.require(result.get('version') == 1, 'unsupported stored evidence version')
    specs = {s['id']: s for s in run.load_scenarios(scenario_dir or run.HERE/'scenarios')}
    fallbacks = result.get('manifest', {}).get('fallbacks')
    checks.require(fallbacks is not None, 'stored server fallback constants missing')
    result['rejudgment'] = {'source': str(source), 'source_sha256': run.digest(source),
                            'at': dt.datetime.now(dt.timezone.utc).isoformat(),
                            'assertions_sha256': run.digest(run.HERE/'assertions.py'),
                            'suite_sha256': {p.name: run.digest(p) for p in run.HERE.glob('*.py')},
                            'state_method': 'saved full snapshots or version-1 seed plus complete top-level diffs',
                            'missing_evidence': []}
    for scenario in result['scenarios']:
        scenario['original_outcome'] = scenario['outcome']
        spec = specs.get(scenario['id'])
        if spec is None:
            scenario.update(outcome='incomplete', error='current scenario specification missing')
            result['rejudgment']['missing_evidence'].append(scenario['id'] + ': specification')
            continue
        scenario['rejudged_scenario_sha256'] = spec['_sha256']
        scenario['needs'] = spec.get('needs', [])
        if spec.get('baseline_note'):
            scenario['baseline_note'] = spec['baseline_note']
        features = scenario.get('features', [])
        missing = sorted(set(scenario['needs']) - set(features))
        scenario['unsupported'] = missing
        history, previous = {}, scenario.get('seed_state')
        old_turns = {t['id']: t for t in scenario['turns']}
        turns, failures, incomplete = [], [], False
        if scenario.get('failure_stage') == 'seed' or scenario['original_outcome'] == 'skipped':
            continue
        for turn in spec['turns']:
            record = old_turns.get(turn['id'], {'id': turn['id'], 'outcome': 'blocked'})
            record['original_outcome'] = record['outcome']
            record['original_failed_assertion'] = record.pop('failed_assertion', None)
            record['original_expect'] = record.get('expect')
            record['expect'] = turn['expect']
            turns.append(record)
            try:
                if record['original_outcome'] in ('blocked', 'skipped'):
                    if failures:
                        record.update(outcome='blocked', failed_assertion='earlier recorded turn still fails')
                        continue
                    raise MissingEvidence('turn was never executed: request, entry, HTTP status, state reads and call evidence')
                for key in ('entry', 'request', 'http_status', 'model_calls', 'transport_attempts', 'artifacts'):
                    if key not in record:
                        raise MissingEvidence(key)
                if 'send' in turn:
                    request = record['request']
                    if not request or any(request[2].get(k) != v for k, v in turn['send'].items()
                                          if k not in ('photos', 'audio')):
                        raise MissingEvidence('recorded request differs from current scenario')
                    expected_media = [('image', p) for p in turn['send'].get('photos', [])]
                    if turn['send'].get('audio'):
                        expected_media.append(('audio', turn['send']['audio']))
                    if [list(m) for m in expected_media] != [list(m) for m in request[3]]:
                        raise MissingEvidence('recorded media differs from current scenario')
                before, after = reconstruct(record, previous)
                previous = after
                if turn.get('action') == 'isolation' and not record.get('action_evidence'):
                    raise MissingEvidence('foreign-entry GET and nonexistent-entry GET status/bodies; peer GET /fuel/day')
                execution = (record['artifacts'].get('receipt') or {}).get('execution')
                if 'repair' not in record:
                    account_id = scenario['seed_state']['account']['account_id']
                    record['repair'] = run.repair_evidence(directory/'root', account_id,
                                                           record['entry'].get('entry_id'), execution)
                record['repaired'] = record['model_calls'] == 2 and record['repair'].get('attempted', record['repair']['verified'])
                record['failure_stage'] = 'assertion'
                run.judge_turn(record, turn, before, after, fallbacks, scenario['seed_state'], history)
                record['outcome'] = 'repaired_pass' if record['repaired'] else 'pass'
                record.pop('failure_stage', None)
            except MissingEvidence as error:
                incomplete = True
                record.update(outcome='incomplete', missing_evidence=str(error), failed_assertion='missing evidence: ' + str(error))
                result['rejudgment']['missing_evidence'].append(scenario['id'] + '/' + turn['id'] + ': ' + str(error))
            except (checks.CheckError, KeyError, TypeError, IndexError) as error:
                if isinstance(error, checks.CheckError):
                    record.update(outcome='fail', failed_assertion=str(error))
                    failures.append('expected_baseline_failure' if run.expected_failure(record, missing) else 'fail')
                else:
                    incomplete = True
                    message = 'assertion input unavailable: ' + type(error).__name__ + ': ' + str(error)
                    record.update(outcome='incomplete', missing_evidence=message, failed_assertion=message)
                    result['rejudgment']['missing_evidence'].append(scenario['id'] + '/' + turn['id'] + ': ' + message)
            history[turn['id']] = record
        scenario['turns'] = turns
        scenario['outcome'] = ('fail' if 'fail' in failures else 'expected_baseline_failure' if failures else
                               'incomplete' if incomplete else 'repaired_pass' if any(t.get('repaired') for t in turns) else 'pass')
    reports.write_reports(directory, result, baseline, stem='report.rejudged')
    return result
