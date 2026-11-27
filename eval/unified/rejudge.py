"""Rejudge saved observations without a transport, process, or database connection."""
import copy
import datetime as dt
import json
import hashlib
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


def execution_spec(spec):
    if not spec:
        return None
    # Compare the whole execution specification, including removed and future fields.
    excluded = {'expect', 'review', 'needs', 'depends_on', 'baseline_note', 'order', 'category', 'cohort'}
    return {k: ([{x: v for x, v in t.items() if x not in excluded and not x.startswith('_')} for t in value]
                if k == 'turns' else value)
            for k, value in spec.items() if k not in excluded and not k.startswith('_')}


def recorded_inputs(scenario, manifest, spec):
    if 'input_sha256' in scenario:
        return scenario['input_sha256']
    # Legacy manifests retain seed and media hashes, but no canned-answer hashes.
    current = run.execution_inputs(spec)
    return {'seed_implementation': manifest.get('suite_sha256', {}).get('seeds.py'),
            'seed_files': {name: manifest.get('data_sha256', {}).get('fixtures/'+name)
                           for name in current['seed_files']},
            'media': {name: manifest.get('fixtures', {}).get(name, {}).get('sha256')
                      for name in current['media']}, 'model_answers': {}}


def rejudge(directory, scenario_dir=None, baseline=None):
    directory = Path(directory).resolve()
    source = directory/'report.json'
    result = json.loads(source.read_text())
    checks.require(result.get('version') == 1, 'unsupported stored evidence version')
    specs = {s['id']: s for s in run.load_scenarios(scenario_dir or run.HERE/'scenarios')}
    fallbacks = result.get('manifest', {}).get('fallbacks')
    checks.require(fallbacks is not None, 'stored server fallback constants missing')
    result['rejudgment'] = {'source': str(source), 'source_sha256': run.digest(source),
        'at': dt.datetime.now(dt.timezone.utc).isoformat(),
        'recording_suite_sha256': result['manifest'].get('suite_sha256'),
        'judging_suite_sha256': {p.name: run.digest(p) for p in run.HERE.glob('*.py')},
        'state_method': 'saved full snapshots or version-1 seed plus complete top-level diffs', 'missing_evidence': []}
    review_path = directory/'semantic-review.json'
    reviews = json.loads(review_path.read_text()) if review_path.exists() else {}
    archived_path = directory/'recording-specifications.json'
    archived = json.loads(archived_path.read_text()).get('specifications', {}) if archived_path.exists() else {}
    observed = set()
    for scenario in result['scenarios']:
        observed.add(scenario['id'])
        scenario['original_outcome'] = scenario['outcome']
        spec = specs.get(scenario['id'])
        if spec:
            scenario['review'] = spec.get('review')
        recorded_spec = scenario.get('specification')
        raw = archived.get(scenario['id'])
        if recorded_spec is None and raw and hashlib.sha256(raw.encode()).hexdigest() == scenario.get('scenario_sha256'):
            recorded_spec = json.loads(raw)
            scenario['recorded_specification_source'] = 'hash-verified recording-specifications.json'
        if recorded_spec is None and spec and spec['_sha256'] == scenario.get('scenario_sha256'):
            recorded_spec = spec
            scenario['recorded_specification_source'] = 'identical scenario file SHA-256'
        inputs_match = False
        if spec and recorded_spec:
            try:
                inputs_match = run.execution_inputs(spec) == recorded_inputs(scenario, result['manifest'], recorded_spec)
            except (OSError, KeyError) as error:
                scenario['input_error'] = str(error)
        if spec is None or execution_spec(spec) != execution_spec(recorded_spec) or not inputs_match:
            scenario.update(outcome='incomplete', error='specification changed')
            if not inputs_match:
                scenario['input_error'] = scenario.get('input_error', 'input contents changed or recording hashes missing')
            for t in scenario['turns']:
                t.update(original_outcome=t['outcome'], outcome='incomplete', failed_assertion='specification changed')
            continue
        scenario['review'] = spec.get('review')
        scenario['rejudged_scenario_sha256'] = spec['_sha256']
        scenario['needs'] = spec.get('needs', [])
        missing = sorted(set(scenario['needs'])-set(scenario.get('features', [])))
        scenario['unsupported'] = missing
        history, previous = {}, scenario.get('seed_state')
        old_turns = {t['id']: t for t in scenario['turns']}
        turns = []
        for turn in spec['turns']:
            record = copy.deepcopy(old_turns.get(turn['id'], {'id': turn['id'], 'outcome': 'incomplete'}))
            record['original_outcome'] = record['outcome']
            record['original_failed_assertion'] = record.pop('failed_assertion', None)
            record['expect'] = turn['expect']
            turns.append(record)
            try:
                for key in ('entry','request','http_status','model_calls','transport_attempts','artifacts'):
                    if key not in record:
                        raise MissingEvidence(key + ': step did not run or evidence was not stored')
                before, after = reconstruct(record, previous)
                previous = after
                run.finalize_repair(record)
                record['failure_stage'] = 'assertion'
                run.judge_turn(record, turn, before, after, fallbacks, scenario['seed_state'], history)
                record['outcome'] = 'repaired_pass' if record['repaired'] else 'pass'
            except checks.EvidenceError as error:
                record.update(outcome=error.verdict, missing_evidence=str(error), failed_assertion=str(error))
            except (MissingEvidence, KeyError, TypeError, IndexError) as error:
                record.update(outcome='incomplete', missing_evidence=str(error), failed_assertion=str(error))
            except checks.CheckError as error:
                record.update(outcome='fail', failed_assertion=str(error))
                if run.expected_failure(record, missing):
                    record['outcome'] = 'expected_failure'
            history[turn['id']] = record
        scenario['turns'] = turns
        outcomes = {t['outcome'] for t in turns}
        scenario['outcome'] = next((s for s in ('fail','incomplete','unverified','expected_failure','repaired_pass') if s in outcomes), 'pass')
        reports.merge_review(scenario, spec, reviews, recording_sha256=result['rejudgment']['source_sha256'])
    for key in sorted(specs.keys()-observed):
        result['scenarios'].append({'id': key, 'category': specs[key]['category'], 'specification': specs[key],
            'outcome': 'incomplete', 'error': 'scenario did not run', 'turns': []})
    reports.write_reports(directory, result, baseline, stem='report.rejudged')
    return result
