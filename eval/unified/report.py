"""Write sanitized JSON, JUnit and standalone HTML reports."""
from collections import Counter, defaultdict
import html
import hashlib
import json
import math
from pathlib import Path
import xml.etree.ElementTree as ET

SUCCESS = ('pass', 'repaired_pass')


def percentile(values, q):
    if not values:
        return None
    ordered = sorted(values)
    return ordered[max(0, math.ceil(q*len(ordered))-1)]


def summarize(report, baseline=None):
    categories = defaultdict(Counter)
    supported = defaultdict(Counter)
    category_repairs = defaultdict(Counter)
    cohorts = defaultdict(list)
    attempts = repairs = calls = 0
    for scenario in report['scenarios']:
        categories[scenario['category']][scenario['outcome']] += 1
        if set(scenario.get('needs', [])) <= set(scenario.get('features', [])):
            supported[scenario['category']]['total'] += 1
            supported[scenario['category']]['passed'] += scenario['outcome'] in SUCCESS
        for turn in scenario['turns']:
            count = max(turn.get('model_calls', 0), turn.get('transport_attempts', 0))
            calls += count
            if count:
                attempts += 1
                repaired = bool(turn.get('repaired') or count >= 2)
                repairs += repaired
                category_repairs[scenario['category']]['model_turns'] += 1
                category_repairs[scenario['category']]['repaired_turns'] += repaired
            if 'latency_without_pacing' in turn and (count or turn.get('natural_language')):
                cohort = turn.get('cohort', 'text')
                cohorts[cohort].append(turn)
                if cohort in ('goals', 'correction'):
                    cohorts['text'].append(turn)
    category_rates = {}
    for key, value in categories.items():
        supported_count = supported[key]['total']
        repair_count = category_repairs[key]['model_turns']
        category_rates[key] = {name: value[name] for name in
                               ('pass', 'repaired_pass', 'expected_failure', 'fail', 'incomplete', 'unverified', 'needs_review', 'error', 'skipped')}
        category_rates[key].update(total=sum(value.values()),
                                  supported_total=supported_count, supported_passed=supported[key]['passed'],
                                  pass_rate=supported[key]['passed']/supported_count if supported_count else None,
                                  model_turns=repair_count, repaired_turns=category_repairs[key]['repaired_turns'],
                                  repair_rate=category_repairs[key]['repaired_turns']/repair_count if repair_count else None)
    latency = {}
    for cohort, turns in cohorts.items():
        values = [t['latency_without_pacing'] for t in turns]
        latency[cohort] = {'n': len(values), 'p50': percentile(values, .5), 'p90': percentile(values, .9),
                           'model_p50': percentile([t['model_latency'] for t in turns], .5),
                           'model_p90': percentile([t['model_latency'] for t in turns], .9),
                           'failure_samples': sum(t['outcome'] not in SUCCESS for t in turns),
                           'queue_wait_total': sum(t['queue_wait'] for t in turns)}
    old = {}
    old_turns = {}
    if baseline:
        previous = json.loads(Path(baseline).read_text())['scenarios']
        old = {s['id']: s['outcome'] for s in previous}
        old_turns = {(s['id'], t['id']): t['outcome'] for s in previous for t in s.get('turns', [])}
    new_failures = [s['id'] for s in report['scenarios'] if baseline and s['outcome'] in ('fail', 'error', 'expected_failure')
                    and old.get(s['id']) in SUCCESS]
    new_failures += [s['id']+'/'+t['id'] for s in report['scenarios'] for t in s['turns']
                     if s['id'] not in new_failures and t['outcome'] == 'fail'
                     and old_turns.get((s['id'], t['id'])) in SUCCESS]
    selected_pass = bool(report['scenarios']) and not report.get('fatal_error') and all(s['outcome'] in SUCCESS for s in report['scenarios'])
    inventory = json.loads((Path(__file__).parent/'inventory.json').read_text())
    required = set(inventory.get('required_l1', inventory['implemented']))
    waived = {w['case'] for w in inventory.get('waivers', []) if w.get('by') == 'lead' and w.get('reason') and w.get('date')}
    observed = {s['id']: s['outcome'] for s in report['scenarios']}
    missing = sorted(required-waived-observed.keys())
    gate = {'all_selected_l1': selected_pass,
            'mandatory_l1': selected_pass and not missing and all(observed.get(k) in SUCCESS for k in required-waived),
            'repair_rate': repairs/attempts if attempts else None, 'latency': {},
            'repair_gate': 'insufficient_samples' if not attempts else 'pass' if repairs/attempts < .03 else 'fail',
            'external_requirements': ['deterministic protocol and Swift checks', 'all ten L2 flows',
                                      'rollback projections, pending controls and old receipt replay',
                                      'compact/3 versus compact/4 food latency comparison',
                                      'owner fixture values confirmed against original incident'],
            'release_pass': False, 'inventory_missing': missing, 'waivers': inventory.get('waivers', [])}
    for name, p50, p90 in [('text', 12, 20), ('photo', 20, 35), ('large-paste', None, 60)]:
        values = latency.get(name, {})
        gate['latency'][name] = ('insufficient_samples' if values.get('n', 0) < 20 else
                                'pass' if (p50 is None or values['p50'] <= p50) and values['p90'] <= p90 else 'fail')
    gate['mandatory_l1_status'] = 'incomplete' if missing or any(observed.get(k) in ('incomplete','unverified','needs_review') for k in required-waived) else 'pass' if gate['mandatory_l1'] else 'fail'
    all_calls = report.get('all_call_evidence', {})
    gate['call_accounting'] = 'pass' if all_calls.get('model_calls', calls) == calls == all_calls.get('transport_attempts', calls) else 'fail'
    gate['required_pass'] = gate['call_accounting'] == 'pass' and gate['mandatory_l1'] and gate['repair_gate'] == 'pass' and all(v == 'pass' for v in gate['latency'].values())
    return {'categories': category_rates, 'latency': latency, 'model_calls': report.get('all_call_evidence', {}).get('model_calls', calls),
            'calls_outside_scenario_turns': report.get('all_call_evidence', {}).get('model_calls', calls)-calls,
            'model_turns': attempts, 'repaired_turns': repairs, 'repair_rate': repairs/attempts if attempts else None,
            'new_failures_compared_with_previous_run': new_failures,
            'unseen_in_baseline': [s['id'] for s in report['scenarios'] if baseline and s['id'] not in old], 'gate': gate}


def write_reports(directory, report, baseline=None, stem='report'):
    directory = Path(directory)
    report['summary'] = summarize(report, baseline)
    serialized = json.dumps(report, ensure_ascii=False, indent=2)
    (directory/(stem + '.json')).write_text(serialized + '\n')
    recording_hash = report.get('rejudgment', {}).get('source_sha256') or hashlib.sha256((serialized+'\n').encode()).hexdigest()
    review_sheet(directory, report, recording_sha256=recording_hash)
    suite = ET.Element('testsuite', name='Fuel unified L1')
    failures = skipped = 0
    for scenario in report['scenarios']:
        turns = scenario['turns'] or [{'id': scenario.get('failure_stage', 'scenario'), 'outcome': scenario['outcome'],
                                        'failed_assertion': scenario.get('error', '')}]
        for turn in turns:
            case = ET.SubElement(suite, 'testcase', classname=scenario['id'], name=turn['id'], time=str(turn.get('end_to_end', 0)))
            if turn['outcome'] in ('blocked', 'skipped', 'incomplete'):
                skipped += 1
                ET.SubElement(case, 'skipped', message=turn.get('failed_assertion', 'unsupported feature'))
            elif turn['outcome'] not in SUCCESS:
                failures += 1
                node = ET.SubElement(case, 'failure', type=scenario['outcome'], message=turn.get('failed_assertion', scenario.get('error', 'failed')))
                node.text = json.dumps(turn, ensure_ascii=False)
            ET.SubElement(case, 'system-out').text = json.dumps(turn, ensure_ascii=False)
    for scenario in report['scenarios']:
        if scenario['outcome'] not in SUCCESS and scenario['turns'] and all(t['outcome'] in SUCCESS for t in scenario['turns']):
            case = ET.SubElement(suite, 'testcase', classname=scenario['id'], name='scenario-verdict')
            ET.SubElement(case, 'failure', type=scenario['outcome'], message=scenario.get('review') or scenario.get('error') or scenario['outcome'])
            failures += 1
    if report.get('fatal_error'):
        case = ET.SubElement(suite, 'testcase', classname='runner', name='fatal')
        ET.SubElement(case, 'error', message=report['fatal_error'])
    suite.set('tests', str(len(suite)))
    suite.set('failures', str(failures))
    suite.set('skipped', str(skipped))
    suite.set('errors', str(int(bool(report.get('fatal_error')))))
    ET.ElementTree(suite).write(directory/('junit.xml' if stem == 'report' else stem + '.junit.xml'), encoding='utf-8', xml_declaration=True)
    esc = lambda v: html.escape(str(v))
    parts = ['<!doctype html><html lang="en"><meta charset="utf-8"><title>Fuel unified L1</title>',
             '<style>body{font:16px system-ui;margin:2em;max-width:1100px}pre{white-space:pre-wrap;overflow-wrap:anywhere;background:#eee;padding:1em}table{border-collapse:collapse}td,th{padding:.4em;border:1px solid #bbb}details{margin:.7em 0}.fail,.error{color:#a00}.pass{color:#173}</style>',
             '<h1>Fuel unified L1</h1><p>' + ('Offline rejudgment of recorded first-run evidence.' if report.get('rejudgment') else 'First-run results.')
             + ' Missing evidence and pending human reviews do not pass. Supported rates use advertised features.</p>',
             '<h2>Summary and gate</h2><pre>' + esc(json.dumps(report['summary'], indent=2)) + '</pre>']
    table = ['<h2>Categories</h2><table><tr><th>Category</th><th>Pass</th><th>Repaired pass</th>',
             '<th>Expected failure</th><th>Fail</th><th>Incomplete</th><th>Unverified</th><th>Needs review</th><th>Supported pass rate</th><th>Repair rate</th></tr>']
    for category, counts in report['summary']['categories'].items():
        rate = lambda value: 'n/a' if value is None else f'{value:.1%}'
        cells = [category] + [counts[key] for key in ('pass', 'repaired_pass', 'expected_failure', 'fail', 'incomplete', 'unverified', 'needs_review')]
        cells += [rate(counts['pass_rate']), rate(counts['repair_rate'])]
        table.append('<tr>' + ''.join('<td>' + esc(cell) + '</td>' for cell in cells) + '</tr>')
    parts.append(''.join(table) + '</table>')
    if report.get('rejudgment'):
        parts.append('<h2>Offline evidence limits</h2><pre>' + esc(json.dumps(report['rejudgment'], indent=2)) + '</pre>')
    if report.get('fatal_error'):
        parts.append('<p class="error">' + esc(report['fatal_error']) + '</p>')
    for scenario in report['scenarios']:
        parts.append('<h2>' + esc(scenario['id']) + ': ' + esc(scenario['outcome']) + '</h2>')
        if scenario.get('baseline_note'):
            parts.append('<p>' + esc(scenario['baseline_note']) + '</p>')
        if scenario.get('error'):
            parts.append('<pre>' + esc(scenario['error']) + '</pre>')
        for turn in scenario['turns']:
            evidence = {k: turn.get(k) for k in ('request', 'reply', 'failed_assertion', 'failure_class', 'state_diff', 'entry',
                                                'model_calls', 'calls', 'repair', 'artifacts', 'missing_evidence',
                                                'queue_wait', 'model_latency', 'end_to_end')}
            parts.append('<details><summary class="' + esc(turn['outcome']) + '">' + esc(turn['id']) + ': ' + esc(turn['outcome']) + '</summary><pre>' + esc(json.dumps(evidence, ensure_ascii=False, indent=2)) + '</pre></details>')
    parts.append('<details><summary>Version manifest</summary><pre>' + esc(json.dumps(report['manifest'], indent=2)) + '</pre></details></html>')
    (directory/(stem + '.html')).write_text('\n'.join(parts) + '\n')


def review_binding(scenario, question, recording_sha256):
    return {'recording_sha256': recording_sha256, 'question': question,
            'turns': [{'id': t['id'], 'turn_id': t.get('entry', {}).get('turn_id'),
                       'reply': t.get('reply')} for t in scenario['turns']]}


def review_sheet(directory, report, *, recording_sha256=None):
    sheet = {}
    for scenario in report['scenarios']:
        question = scenario.get('review') or scenario.get('specification', {}).get('review')
        if question:
            sheet[scenario['id']] = {'question': question, 'outcome': scenario['outcome'],
                'replies': [{'turn': t['id'], 'text': t.get('reply', '')} for t in scenario['turns'] if 'reply' in t],
                'binding': review_binding(scenario, question, recording_sha256),
                'semantic_review': scenario.get('semantic_review')}
    (Path(directory)/'review-sheet.json').write_text(json.dumps(sheet, ensure_ascii=False, indent=2)+'\n')


def merge_review(scenario, spec, reviews, *, recording_sha256=None):
    if not spec.get('review'):
        return
    scenario['review'] = spec['review']
    scenario.pop('semantic_review', None)
    if scenario['outcome'] not in SUCCESS + ('needs_review',):
        return
    decision = reviews.get(scenario['id'])
    if not decision:
        scenario['outcome'] = 'needs_review'
        return
    if not recording_sha256 or decision.get('binding') != review_binding(scenario, spec['review'], recording_sha256):
        scenario.update(outcome='needs_review', review_error='semantic decision does not match recorded evidence and question')
        return
    if decision.get('verdict') not in ('pass', 'fail') or not decision.get('by') or not isinstance(decision.get('note'), str):
        scenario.update(outcome='incomplete', error='invalid semantic-review record')
        return
    scenario['semantic_review'] = decision
    scenario['outcome'] = ('repaired_pass' if any(t.get('repaired') for t in scenario['turns']) else 'pass') if decision['verdict'] == 'pass' else 'fail'
