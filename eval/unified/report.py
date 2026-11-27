"""Write sanitized JSON, JUnit and standalone HTML reports."""
from collections import Counter, defaultdict
import html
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
        if 'unified_chat_v1' not in scenario.get('needs', []):
            supported[scenario['category']]['total'] += 1
            supported[scenario['category']]['passed'] += scenario['outcome'] in SUCCESS
        for turn in scenario['turns']:
            count = turn.get('model_calls', 0)
            calls += count
            if count:
                attempts += 1
                repaired = bool(turn.get('repaired'))
                repairs += repaired
                category_repairs[scenario['category']]['model_turns'] += 1
                category_repairs[scenario['category']]['repaired_turns'] += repaired
            if 'latency_without_pacing' in turn and (count or turn.get('natural_language')):
                cohorts[turn.get('cohort', 'text')].append(turn)
    category_rates = {}
    for key, value in categories.items():
        supported_count = supported[key]['total']
        repair_count = category_repairs[key]['model_turns']
        category_rates[key] = {name: value[name] for name in
                               ('pass', 'repaired_pass', 'expected_baseline_failure', 'fail', 'incomplete', 'error', 'skipped')}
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
    new_failures = [s['id'] for s in report['scenarios'] if baseline and s['outcome'] in ('fail', 'error', 'expected_baseline_failure')
                    and old.get(s['id']) in SUCCESS]
    new_failures += [s['id']+'/'+t['id'] for s in report['scenarios'] for t in s['turns']
                     if s['id'] not in new_failures and t['outcome'] == 'fail'
                     and old_turns.get((s['id'], t['id'])) in SUCCESS]
    selected_pass = bool(report['scenarios']) and not report.get('fatal_error') and all(s['outcome'] in SUCCESS for s in report['scenarios'])
    gate = {'all_selected_l1': selected_pass,
            'mandatory_l1': selected_pass and report['manifest'].get('full_inventory_selected', False),
            'repair_rate': repairs/attempts if attempts else None, 'latency': {},
            'repair_gate': 'insufficient_samples' if not attempts else 'pass' if repairs/attempts < .03 else 'fail',
            'external_requirements': ['deterministic protocol and Swift checks', 'all ten L2 flows',
                                      'compact/3 versus compact/4 food latency comparison',
                                      'owner fixture values confirmed against original incident'],
            'release_pass': False}
    for name, p50, p90 in [('text', 12, 20), ('photo', 20, 35), ('large-paste', None, 60)]:
        values = latency.get(name, {})
        gate['latency'][name] = ('insufficient_samples' if values.get('n', 0) < 20 else
                                'pass' if (p50 is None or values['p50'] <= p50) and values['p90'] <= p90 else 'fail')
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
             + ' Expected baseline failures and incomplete evidence still fail the release gate. Pass rate excludes scenarios needing unified_chat_v1.</p>',
             '<h2>Summary and gate</h2><pre>' + esc(json.dumps(report['summary'], indent=2)) + '</pre>']
    table = ['<h2>Categories</h2><table><tr><th>Category</th><th>Pass</th><th>Repaired pass</th>',
             '<th>Expected baseline failure</th><th>Fail</th><th>Incomplete</th><th>Pass rate without unified_chat_v1</th><th>Repair rate</th></tr>']
    for category, counts in report['summary']['categories'].items():
        rate = lambda value: 'n/a' if value is None else f'{value:.1%}'
        cells = [category] + [counts[key] for key in ('pass', 'repaired_pass', 'expected_baseline_failure', 'fail', 'incomplete')]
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
