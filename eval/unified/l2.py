#!/usr/bin/env python3
"""Serve and verify disposable Level 2 simulator accounts."""
import argparse
import atexit
from collections import Counter
from contextlib import closing
import datetime as dt
import hashlib
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import shlex
import signal
import sqlite3
import sys
import threading
import time
import urllib.parse
import uuid

sys.dont_write_bytecode = True
from run import Instance, configuration, API, Transport, ScenarioClock, Inspector, Redactor, Evidence, Lease
from seeds import add_items, put_goals, food

HERE = Path(__file__).resolve().parent
BASE = ('L2-02', 'L2-03', 'L2-06', 'L2-07', 'L2-08', 'L2-09')
RESERVED = ('L2-01', 'L2-04', 'L2-05', 'L2-10', 'L2-10m')
SANDWICH = 'Frango azeitona sandwich'


def require(condition, message):
    if not condition:
        raise ValueError(message)


def select_flows(groups, available):
    available = list(available)
    if groups is None:
        return available
    selected = []
    for group in groups:
        for flow in group.split(','):
            flow = flow.strip()
            require(flow in available, 'unknown or unavailable flow: ' + repr(flow))
            if flow not in selected:
                selected.append(flow)
    require(bool(selected), 'select at least one flow')
    return selected


def run_flows(manifest):
    return manifest.get('selected_flows', list(manifest['flows']))


def report_flows(manifest):
    return manifest.get('available_flows', list(BASE + (RESERVED if manifest['unified'] else ())))


def digest(path):
    with Path(path).open('rb') as source:
        h = hashlib.sha256()
        for chunk in iter(lambda: source.read(1024 * 1024), b''):
            h.update(chunk)
    return h.hexdigest()


def write_json(path, value, redactor=None):
    if redactor:
        value = redactor.clean(value)
    with Path(path).open('w', encoding='utf-8') as stream:
        json.dump(value, stream, indent=2, ensure_ascii=False)
        stream.write('\n')


def write_secrets(path, value):
    # Create with private permissions before writing any credential.
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, 'w', encoding='utf-8') as stream:
        os.fchmod(stream.fileno(), 0o600)
        json.dump(value, stream, indent=2)
        stream.write('\n')


def listen_host(value):
    try:
        address = ipaddress.ip_address(value)
    except ValueError:
        raise ValueError('listen-host must be 127.0.0.1 or a tailnet IPv4 address') from None
    require(str(address) == '127.0.0.1' or
            address in ipaddress.ip_network('100.64.0.0/10'),
            'listen-host must be 127.0.0.1 or in 100.64.0.0/10')
    return str(address)


def scenario_clock(offset, now=None):
    require(re.fullmatch(r'[+-](?:0\d|1[0-4]):[0-5]\d', offset), 'invalid UTC offset')
    hours, minutes = map(int, offset[1:].split(':'))
    require(hours < 14 or minutes == 0, 'UTC offset exceeds fourteen hours')
    # L2 never seeds goals, so it needs no Etc/GMT calendar name.
    clock = ScenarioClock(offset[:4] + '00', now=now)
    if minutes:
        clock.offset += minutes * (1 if offset[0] == '+' else -1)
        clock.zone = dt.timezone(dt.timedelta(minutes=clock.offset))
        today = clock.now().astimezone(clock.zone).date()
        shift = today - clock.today
        clock.dates = {k: (dt.date.fromisoformat(v) + shift).isoformat() for k, v in clock.dates.items()}
        clock.today = today
        clock.zone_name = None
    return clock


def check_start(clock):
    local = dt.datetime.fromisoformat(clock.local_time())
    require(not (local.time() >= dt.time(23, 15) or local.time() < dt.time(0, 15)),
            'refusing to start between 23:15 and 00:15 in the simulator offset')
    return local


def run_directory(value, new=False):
    directory = Path(value).resolve()
    require((HERE / 'runs').resolve() in directory.parents, 'run-dir must be under eval/unified/runs/')
    if new:
        directory.mkdir(mode=0o700, parents=True, exist_ok=False)
        directory.chmod(0o700)
        for name in ('state', 'root', 'tmp'):
            (directory / name).mkdir(mode=0o700)
        (directory / 'TEST_INSTANCE').write_text('Fuel unified L2. Disposable accounts.\n')
    else:
        require((directory / 'TEST_INSTANCE').is_file(), 'test instance marker missing')
        require(directory.stat().st_mode & 0o777 == 0o700, 'run-dir must have mode 0700')
    return directory


def seed_spec(flow):
    if flow == 'L2-06':
        rows = json.loads((HERE / 'fixtures/incident-items.json').read_text())['items']
        by_name = {row['item']: row for row in rows}
        names = ('Pizza base', 'Mozzarella', 'Tomato sauce', 'Catupiry cheese',
                 'Shredded chicken', 'Olives', 'Mushrooms', 'Onion', 'Bell pepper',
                 'Parmesan', 'Panettone', 'Chocolate panettone', 'Orange juice')
        foods = [dict(by_name[name]) for name in names]
        foods[-1].update(kind='drink', volume_ml=100)
        sandwich = dict(rows[0], item=SANDWICH)
        return [{'day': 'today', 'time': '08:00', 'items': foods[:6]},
                {'day': 'today', 'time': '12:30', 'items': [sandwich]},
                {'day': 'today', 'time': '13:30', 'items': foods[6:]}]
    if flow == 'L2-08':
        skyr = food('Skyr', 250, 150, 27.5, 10, .5)
        return [{'day': 'day_minus_2', 'time': '08:00',
                 'items': [skyr, food('Banana', 120, 106.8, 1.3, 24.2, .4, 3.1)]},
                {'day': 'yesterday', 'time': '08:00',
                 'items': [skyr, food('Oats', 60, 228, 7.8, 36, 4.2, 6)]}]
    return []


def wall_time(item, clock):
    stamp = dt.datetime.fromisoformat(item['eaten_at'].replace('Z', '+00:00'))
    require(stamp.tzinfo is not None, 'server item timestamp has no offset')
    return stamp.astimezone(clock.zone).strftime('%H:%M:%S')


def item_reference(item, date, clock):
    return {'id': item.get('item_id') or item['row_key'], 'version': item.get('version'),
            'date': date, 'time': wall_time(item, clock),
            'eaten_at': item['eaten_at'], 'item': item['item'],
            'portion_g': item['portion_g'], 'kcal': item['macros']['kcal']}


def food_identity(reference, with_time=False):
    identity = (reference['item'], reference['portion_g'], reference['kcal'])
    return identity + (reference['time'],) if with_time else identity


def day_identity(item, clock, with_time=False):
    reference = {'item': item['item'], 'portion_g': item['portion_g'], 'kcal': item['macros']['kcal']}
    if with_time:
        reference['time'] = wall_time(item, clock)
    return food_identity(reference, with_time)


def read_days(api, clock):
    days = {}
    for name in ('today', 'yesterday', 'day_minus_2'):
        days[name] = api('GET', '/fuel/day?date=' + clock.dates[name])
        require(days[name].get('date') == clock.dates[name], 'server returned a different day date')
    return days


def seed_flow(flow, api, clock):
    spec = seed_spec(flow)
    for meal in spec:
        add_items(api, meal['items'], clock, day=meal['day'], hour=meal['time'])
    days = read_days(api, clock)
    reference = []
    for day, view in days.items():
        wanted = [i for meal in spec if meal['day'] == day for i in meal['items']]
        require(sorted(i['item'] for i in view['items']) == sorted(i['item'] for i in wanted),
                flow + ': seed readback differs on ' + day)
        for item in view['items']:
            source = next(i for i in wanted if i['item'] == item['item'])
            require(item['portion_g'] == source['portion_g'], flow + ': seed portion differs')
            for key in ('kcal', 'protein_g', 'carbs_g', 'net_carbs_g', 'fat_g', 'sat_fat_g', 'fiber_g'):
                require(item['macros'].get(key) == source[key], flow + ': seed nutrient differs: ' + key)
            ref = item_reference(item, view['date'], clock)
            expected_time = next(m['time'] for m in spec if m['day'] == day and source in m['items'])
            require(ref['time'] == expected_time + ':00', flow + ': seed clock differs')
            reference.append(ref)
    require(api('GET', '/fuel/goals')['goals'] is None, flow + ': unexpected goals document')
    if flow == 'L2-08':
        buttons = api('GET', '/fuel/buttons')
        require(any(b.get('item', '').casefold() == 'skyr' and b.get('portion_g') == 250
                    for b in buttons['suggested']), flow + ': suggested Skyr 250 g button missing')
        require(not buttons['pinned'], flow + ': seed must not pin a button')
    return {'seeds': spec, 'reference': reference,
            'version_evidence': 'available' if all(r['version'] for r in reference) else 'missing from /fuel/day'}


def seed_selected(manifest, apis, clock, directory, redactor, keep_going, running):
    path = directory / 'l2-manifest.json'
    write_json(path, manifest, redactor)
    for flow in run_flows(manifest):
        require(running(), 'stopped during account seeding')
        spec = manifest['flows'][flow]
        try:
            spec.update(seed_flow(flow, apis[flow], clock))
            spec['seed_status'] = 'ready'
        except Exception as error:
            message = redactor.text(flow + ': seed failed: ' + str(error))
            spec.update(seed_status='seed failed', seed_error=message)
            write_json(path, manifest, redactor)
            if not keep_going:
                raise ValueError(message) from None
            print(message, file=sys.stderr, flush=True)
        write_json(path, manifest, redactor)


def parse_ui(text, flows):
    result = {flow: {'steps': [], 'results': []} for flow in flows}
    for line in text.splitlines():
        match = re.fullmatch(r'L2_STEP (L2-\d{2}m?) (\S+) (ok|fail)(?: (.+))?', line)
        if match and match[1] in result:
            flow, step, status, reason = match.groups()
            if status == 'ok' and reason is not None or status == 'fail' and reason is None:
                continue
            result[flow]['steps'].append({'name': step, 'status': status, 'reason': reason})
        match = re.fullmatch(r'L2_RESULT (L2-\d{2}m?) (pass|fail)', line)
        if match and match[1] in result:
            result[match[1]]['results'].append(match[2])
    for row in result.values():
        failures = [s for s in row['steps'] if s['status'] == 'fail']
        row['status'] = ('incomplete' if not row['results'] else
                         'fail' if len(row['results']) != 1 or row['results'][0] == 'fail' or failures else 'pass')
        row['first_failure'] = ('missing L2_RESULT' if not row['results'] else
                                'duplicate L2_RESULT' if len(row['results']) != 1 else
                                failures[0]['name'] + ': ' + failures[0]['reason'] if failures else
                                'UI reported fail' if row['status'] == 'fail' else None)
    return result


class L2Inspector(Inspector):
    """Extend the shared read-only inspector with admitted turns and pending events."""
    def history(self):
        paths = [p for p in self.root.rglob('fuel.sqlite') if self.account_id in p.parts]
        require(len(paths) == 1, 'account database missing or ambiguous')
        with closing(sqlite3.connect(paths[0].as_uri() + '?mode=ro', uri=True)) as db:
            db.execute('PRAGMA query_only=ON')
            db.row_factory = sqlite3.Row
            turns = [dict(row) for row in db.execute(
                'SELECT id,state,backend,profile,accepted_at,updated_at,metadata FROM turns ORDER BY accepted_at,id')]
            events = [json.loads(row[0]) for row in db.execute(
                "SELECT payload FROM local_events WHERE stream='journal' ORDER BY seq")]
        for turn in turns:
            turn['metadata'] = json.loads(turn['metadata'])
            turn['receipt'] = self.artifacts(turn['id'])['receipt'] or {}
            turn['repair'] = self.repair(turn['id'], turn['receipt'].get('execution'))
        return turns, events


def collect_state(api, clock, inspector):
    days = read_days(api, clock)
    feed, cursor, seen = [], None, set()
    while True:
        page = api('GET', '/fuel/feed?limit=100' + ('&before=' + urllib.parse.quote(cursor, safe='') if cursor else ''))
        feed.extend(page['items'])
        cursor = page.get('next_before')
        if not cursor:
            break
        require(cursor not in seen, 'feed pagination repeated a cursor')
        seen.add(cursor)
    turns, events = inspector.history()
    ids = {x['id'] for x in turns} | {x['entry_id'] for x in feed if x.get('entry_id')}
    entries = {}
    for entry_id in sorted(ids):
        status, entry = api.transport.request('GET', '/fuel/entry/' + urllib.parse.quote(entry_id, safe=''))
        require(status in (200, 202), 'entry inspection HTTP ' + str(status))
        entries[entry_id] = entry
    return {'days': days, 'goals': api('GET', '/fuel/goals')['goals'],
            'buttons': api('GET', '/fuel/buttons'), 'feed': feed, 'turns': turns,
            'events': events, 'entries': entries, 'metadata': inspector.read()}


def epoch(value):
    stamp = dt.datetime.fromisoformat(value.replace('Z', '+00:00'))
    require(stamp.tzinfo is not None, 'evidence timestamp has no UTC offset')
    return stamp.timestamp()


def attribute_calls(states, starts, aggregate):
    # A wrapper invocation must fit exactly one durable account turn interval.
    windows = [(flow, turn) for flow, state in states.items() for turn in state['turns']]
    calls = {flow: {'count': 0, 'turns': {}, 'errors': [], 'latency': []} for flow in states}
    unattributed = []
    for event in starts:
        matches = [(flow, turn) for flow, turn in windows
                   if epoch(turn['accepted_at']) <= event['queued'] <= event['started'] <= epoch(turn['updated_at'])]
        if len(matches) != 1:
            unattributed.append({'event': event, 'reason': 'no unique durable turn interval',
                                 'candidates': [flow + ':' + turn['id'] for flow, turn in matches]})
            continue
        flow, turn = matches[0]
        row = calls[flow]
        row['count'] += 1
        row['turns'].setdefault(turn['id'], []).append(event)
    # Evidence supplies the same journal span and pacing metrics as Level 1.
    # With nonoverlapping turn intervals, journal completion order is turn order.
    ordered = sorted([(flow, turn) for flow, turn in windows if turn['id'] in calls[flow]['turns']],
                     key=lambda pair: epoch(pair[1]['updated_at']))
    traces = aggregate['calls']
    accounting_ok = (not unattributed and aggregate['model_calls'] == len(starts) == len(traces))
    for index, (_, turn) in enumerate(ordered):
        if index and epoch(turn['accepted_at']) < epoch(ordered[index - 1][1]['updated_at']):
            accounting_ok = False
    if not accounting_ok and not unattributed:
        unattributed.append({'reason': 'journal spans cannot be uniquely paired with wrapper starts'})
    cursor = 0
    for flow, turn in ordered:
        row = calls[flow]
        events = row['turns'][turn['id']]
        execution = turn['receipt'].get('execution') or {}
        if execution.get('attempts') != len(events):
            row['errors'].append('receipt and wrapper attempt counts disagree: ' + turn['id'])
        selected = traces[cursor:cursor + len(events)] if accounting_ok else []
        cursor += len(events)
        wait = sum(e['queue_wait'] for e in events)
        span = epoch(turn['updated_at']) - epoch(turn['accepted_at'])
        row.setdefault('latency', []).append({
            'turn_id': turn['id'], 'server_turn_seconds': span, 'pacing_wait': wait,
            'latency_without_pacing': max(0, span - wait),
            'journal_duration': sum(t['duration'] for t in selected) if selected else None,
            'model_latency': max(0, sum(t['duration'] for t in selected) - wait) if selected else None,
            'execution': execution, 'repair': turn['repair']})
        if any(t['class'] != 'ok' for t in selected):
            row['errors'].append('model transport failure')
    for flow, state in states.items():
        for turn in state['turns']:
            expected = (turn['receipt'].get('execution') or {}).get('attempts', 0)
            if expected != len(calls[flow]['turns'].get(turn['id'], [])):
                calls[flow]['errors'].append('missing or excess wrapper evidence: ' + turn['id'])
            if turn['id'] not in calls[flow]['turns']:
                span = epoch(turn['updated_at']) - epoch(turn['accepted_at'])
                calls[flow]['latency'].append({'turn_id': turn['id'], 'server_turn_seconds': span,
                                              'pacing_wait': 0, 'latency_without_pacing': span,
                                              'execution': turn['receipt'].get('execution'),
                                              'model_latency': 0 if expected == 0 else None})
        calls[flow]['entry_latency_ms'] = {identity: entry.get('latency_ms')
                                         for identity, entry in state['entries'].items()}
    if not accounting_ok:
        for row in calls.values():
            row['errors'].append('wrapper/journal attribution is incomplete')
    return calls, unattributed


def judge_server(flow, state, reference, clock, calls):
    failures = []
    def check(ok, message):
        if not ok:
            failures.append(message)
    if flow in RESERVED:
        return {'status': 'incomplete', 'checks': ['reserved flow has no server contract yet'], 'calls': calls['count']}
    today, yesterday = state['days']['today']['items'], state['days']['yesterday']['items']
    turns = state['turns']
    users = [x for x in state['feed'] if x['role'] == 'user' and x.get('entry_id')]
    natural = {x['entry_id'] for x in users if (x.get('text') or '').strip() or x.get('photo_ids')}
    admitted = {t['id'] for t in turns}
    check(natural <= admitted, 'user entry has no admitted turn evidence')
    check(all(t['state'] == 'committed' for t in turns), 'failed or unfinished admitted turn')
    check(all(e.get('status') == 'done' for e in state['entries'].values()), 'failed or unfinished entry')
    check(not calls['errors'], calls['errors'][0] if calls['errors'] else '')
    count = calls['count']
    repaired = count == 2 and flow != 'L2-08'
    check(count in ((0,) if flow == 'L2-08' else (1, 2)), 'unexpected model call count')
    if repaired:
        check(any(t['repair'].get('verified') and len(calls['turns'].get(t['id'], [])) == 2 for t in turns),
              'second call has no structural repair evidence')
    if flow in ('L2-02', 'L2-03'):
        check(len(natural) == 1, 'expected exactly one admitted natural-language turn')
    if flow == 'L2-02':
        names = [i['item'].casefold() for i in today]
        check(len(today) >= 2, 'today needs at least two items')
        check(any('banan' in name for name in names), 'stored banana identity missing')
        check(any(any(term in name for term in ('coff', 'caf', 'kaff')) for name in names), 'stored coffee identity missing')
        check(state['goals'] is None, 'unexpected goals document')
    elif flow == 'L2-03':
        check(len(today) >= 1, 'today needs at least one item')
        check(any(state['entries'].get(entry_id, {}).get('photo_ids') for entry_id in natural), 'entry has no stored photo')
    elif flow == 'L2-06':
        keep = [r for r in reference if r['item'] == SANDWICH]
        moved = [r for r in reference if r['item'] != SANDWICH]
        check(len(reference) == 14 and len(keep) == 1 and len(moved) == 13, 'invalid fourteen-item reference')
        check(len(today) == 1 and len(keep) == 1 and
              day_identity(today[0], clock) == food_identity(keep[0]),
              'today must hold only the seeded sandwich name, portion and energy')
        actual = Counter(day_identity(i, clock, with_time=True) for i in yesterday)
        expected = Counter(food_identity(r, with_time=True) for r in moved)
        check(len(yesterday) == 13 and actual == expected,
              'yesterday must match the thirteen seeded names, portions, energies and clock times')
        pending = {e['pending']['id']: e['pending'] for e in state['events']
                   if e.get('t') == 'protocol_pending' and e.get('pending', {}).get('receipt')}
        consumed = [e['pending']['id'] for e in state['events']
                    if e.get('t') == 'protocol_pending' and e.get('pending', {}).get('consumed')]
        moves = [t for t in turns if any(c.get('kind') in ('move', 'move_day') for c in t['receipt'].get('changes') or [])]
        check(len(consumed) == 1 and consumed[0] in pending and len(moves) == 1,
              'expected one consumed confirmation and one committed move turn')
        if len(moves) == 1:
            move = moves[0]
            check(len(consumed) == 1 and consumed[0] in pending and
                  pending[consumed[0]]['receipt'].get('changes') == move['receipt'].get('changes'),
                  'move does not match the consumed frozen confirmation')
            check(any(b.get('type') == 'undo' and b.get('turn_id') == move['id']
                      for b in state['entries'].get(move['id'], {}).get('blocks', [])), 'move turn is not offered for undo')
            check(not any(t['receipt'].get('reverted_turn_id') == move['id'] for t in turns), 'move turn was reverted')
    elif flow == 'L2-07':
        check(not today, 'today still holds a visible item')
        skyr = {x['entry_id'] for x in users if (x.get('text') or '').casefold().strip() == '200 g skyr'}
        check(len(skyr) == 1, 'expected exactly one 200 g skyr entry')
        reverts = [t for t in turns if t['receipt'].get('reverted_turn_id') in skyr]
        check(len(reverts) == 1, 'skyr turn must be reverted exactly once')
        check(len([t for t in turns if t['receipt'].get('reverted_turn_id')]) == 1,
              'unexpected additional revert')
    elif flow == 'L2-08':
        check(len(today) == 1 and 'skyr' in today[0]['item'].casefold(), 'today must hold one Skyr')
        check(len(today) == 1 and today[0].get('portion_g') == 250, 'Skyr portion must be 250 g')
        check(len(state['buttons']['pinned']) == 1, 'expected one pinned account button')
    elif flow == 'L2-09':
        apples = [x for x in users if x.get('text') == 'One apple']
        check(len(apples) == 1 and len({x['entry_id'] for x in apples}) == 1, 'expected exactly one One apple entry')
        check(len(today) == 1, 'today must hold exactly one item')
    return {'status': 'fail' if failures else 'pass', 'checks': failures,
            'calls': count, 'call_status': 'repaired' if repaired else 'expected' if not failures else 'failed'}


def combine(ui, server):
    if server['status'] == 'seed failed':
        return 'seed failed'
    if ui['status'] == 'incomplete' or server['status'] == 'incomplete':
        return 'incomplete'
    if ui['status'] != 'pass' or server['status'] != 'pass':
        return 'fail'
    return 'repaired' if server.get('call_status') == 'repaired' else 'pass'


def exit_status(rows, unattributed=False):
    rows = [r for r in rows if r.get('selected', True) and r['verdict'] != 'not run']
    if unattributed:
        return 1
    if any(r['verdict'] == 'seed failed' for r in rows):
        return 1
    if any(r['verdict'] == 'incomplete' for r in rows):
        return 2
    return 0 if all(r['verdict'] in ('pass', 'repaired') for r in rows) else 1


def load_run(directory, redactor):
    path = directory / 'l2-secrets.json'
    require(path.stat().st_mode & 0o777 == 0o600, 'l2-secrets.json must have mode 0600')
    secrets = json.loads(path.read_text())
    for token in secrets['tokens'].values():
        redactor.add(token)
    manifest = json.loads((directory / 'l2-manifest.json').read_text())
    require(set(secrets['tokens']) == set(manifest['flows']), 'manifest and secret flows differ')
    require(set(run_flows(manifest)) == set(manifest['flows']), 'manifest selection and accounts differ')
    return secrets, manifest


def emit_env(secrets, unified, output, flows=None):
    require(not output.isatty(), 'env refuses a terminal; pipe credentials directly to the Mac runner')
    values = {'FUEL_L2_SERVER_URL': secrets['server_url']}
    for flow in secrets['tokens'] if flows is None else flows:
        values['FUEL_L2_TOKEN_' + flow[3:].upper()] = secrets['tokens'][flow]
    values.update(FUEL_L2_PHOTO_SHA256=secrets['photo']['sha256'], FUEL_L2_REQUIRE='1')
    if unified:
        values['FUEL_L2_UNIFIED'] = '1'
    for key, value in values.items():
        require('\n' not in value and '\r' not in value, 'environment values must fit one line')
    for key, value in values.items():
        output.write(key + '=' + shlex.quote(value) + '\n')


def serve(args, redactor):
    available = BASE + (RESERVED if args.unified else ())
    flows = select_flows(args.flows, available)
    host = listen_host(args.listen_host)
    require(1024 <= args.port <= 65535 and args.port != 8796, 'invalid or production port')
    require(math.isfinite(args.max_minutes) and args.max_minutes > 0, 'max-minutes must be positive and finite')
    clock = scenario_clock(args.utc_offset)
    local = check_start(clock)
    fixtures = json.loads((HERE / 'fixtures.json').read_text())['media']
    require(args.photo in fixtures, 'unknown photo fixture')
    photo = dict(fixtures[args.photo])
    photo['path'] = str(Path(photo['path']).resolve())
    require(digest(photo['path']) == photo['sha256'], 'photo checksum mismatch')
    binary = Path(args.fueld).resolve()
    binary_hash, codex_hash = digest(binary), digest(args.codex_bin)
    directory = run_directory(args.run_dir, new=True)
    # Reuse the lease policy through configuration's generated model wrapper.
    args.pace = Lease(args.lease, args.pace).pace
    config_path, config = configuration(args, directory)
    config['listen'] = host + ':' + str(args.port)
    if args.unified:
        config['unified_chat_enabled'] = True
    config_path.write_text('# Isolated Fuel L2 test instance.\n' + ''.join(
        key + ' = ' + json.dumps(value) + '\n' for key, value in config.items()))
    config_path.chmod(0o600)
    env = os.environ.copy()
    legacy = uuid.uuid4().hex + uuid.uuid4().hex
    apple = Path(args.apple_test_key).read_text()
    redactor.add(legacy)
    redactor.add(apple)
    for line in apple.splitlines():
        redactor.add(line)
    env.update(FUEL_LEGACY_TOKEN=legacy, APPLE_TEST_KEY=apple, MODEL_KEY='unused', TMPDIR=str(directory / 'tmp'))
    instance = Instance(binary, config_path, directory, env, redactor)
    atexit.register(instance.stop)
    stop = threading.Event()
    def interrupted(signum, frame):
        stop.set()
        raise KeyboardInterrupt()
    previous = {sig: signal.signal(sig, interrupted) for sig in (signal.SIGINT, signal.SIGTERM)}
    midnight = (local + dt.timedelta(days=1)).replace(hour=0, minute=0, second=0, microsecond=0)
    deadline = min(time.monotonic() + args.max_minutes * 60,
                   time.monotonic() + (midnight - clock.now().astimezone(clock.zone)).total_seconds() - 1)
    watchdog = threading.Timer(max(0, deadline - time.monotonic()), lambda: (stop.set(), instance.stop()))
    watchdog.daemon = True
    watchdog.start()
    try:
        accounts = {flow: instance.create_account() for flow in flows}
        url = 'http://' + config['listen']
        apis = {flow: API(Transport(url, account['token'], fixtures)) for flow, account in accounts.items()}
        instance.expected_account = accounts[flows[0]]['account_id']
        require(not stop.is_set(), 'deadline reached before server startup')
        check_start(clock)
        instance.start(apis[flows[0]])
        manifest = {'version': 1, 'started_at': dt.datetime.now(dt.timezone.utc).isoformat(),
                    'utc_offset': args.utc_offset, 'dates': clock.dates, 'unified': args.unified,
                    'selected_flows': flows, 'available_flows': list(available),
                    'binary': str(binary), 'binary_sha256': binary_hash, 'config_sha256': digest(config_path),
                    'codex_binary_sha256': codex_hash, 'config': config,
                    'suite_sha256': {p.name: digest(p) for p in HERE.glob('*.py')},
                    'fixture_sha256': {str(p.relative_to(HERE)): digest(p) for p in (HERE / 'fixtures').glob('*.json')},
                    'media_manifest_sha256': digest(HERE / 'fixtures.json'), 'photo_sha256': photo['sha256'], 'flows': {}}
        manifest['flows'] = {flow: {'account_id': accounts[flow]['account_id'], 'reserved': flow in RESERVED,
                                   'seed_status': 'pending', 'seeds': [], 'reference': []} for flow in flows}
        seed_selected(manifest, apis, clock, directory, redactor, args.keep_going,
                      lambda: not stop.is_set() and time.monotonic() < deadline)
        evidence = Evidence(directory).read((0, 0))
        require(evidence['model_calls'] == 0 and evidence['transport_attempts'] == 0, 'seeding unexpectedly invoked the model')
        clock.local_time()
        require(not stop.is_set() and time.monotonic() < deadline, 'deadline reached during seeding')
        write_json(directory / 'l2-manifest.json', manifest, redactor)
        write_secrets(directory / 'l2-secrets.json', {'server_url': url,
                      'tokens': {flow: a['token'] for flow, a in accounts.items()}, 'photo': photo})
        print('L2_SERVER_READY ' + url, flush=True)
        while not stop.wait(min(1, max(0, deadline - time.monotonic()))):
            if time.monotonic() >= deadline:
                break
            require(instance.process.poll() is None, 'server exited unexpectedly')
        return 0
    except KeyboardInterrupt:
        return 0
    finally:
        watchdog.cancel()
        watchdog.join(timeout=25)
        instance.stop()
        for sig, handler in previous.items():
            signal.signal(sig, handler)
        atexit.unregister(instance.stop)


def write_reports(directory, report, redactor):
    clean = redactor.clean(report)
    write_json(directory / 'l2-report.json', clean)
    lines = []
    for row in clean['flows']:
        failure = row['ui']['first_failure'] or next(iter(row['server']['checks']), None) or '-'
        if row['server']['status'] == 'seed failed':
            failure = row['server']['checks'][0]
        lines.append(f"{row['flow']}: ui={row['ui']['status']} server={row['server']['status']} "
                     f"calls={row['server'].get('calls', '?')} verdict={row['verdict']} first_check={failure}")
    if clean['unattributed']:
        lines.append('unattributed: ' + str(len(clean['unattributed'])) + ' call evidence problems; run failed')
    (directory / 'l2-report.txt').write_text(redactor.text('\n'.join(lines)) + '\n')


def verify(args, redactor):
    directory = run_directory(args.run_dir)
    secrets, manifest = load_run(directory, redactor)
    selected = select_flows(args.flows, run_flows(manifest))
    ui = parse_ui(Path(args.ui_log).read_text(errors='replace'), selected)
    clock = scenario_clock(manifest['utc_offset'])
    require(clock.dates['today'] == manifest['dates']['today'], 'run crossed simulator midnight')
    require(digest(directory / 'config.toml') == manifest['config_sha256'], 'configuration changed')
    states, errors = {}, {}
    for flow, spec in manifest['flows'].items():
        try:
            inspector = L2Inspector(directory / 'root', spec['account_id'])
            if flow not in selected or spec.get('seed_status') == 'seed failed':
                # Attribute other accounts' calls without judging their state.
                turns, _ = inspector.history()
                states[flow] = {'turns': turns, 'entries': {}}
                continue
            api = API(Transport(secrets['server_url'], secrets['tokens'][flow], {}, timeout=30))
            require(api('GET', '/fuel/account')['account_id'] == spec['account_id'], 'account identity mismatch')
            states[flow] = collect_state(api, clock, inspector)
        except Exception as error:
            errors[flow] = redactor.text(str(error))
    aggregate = Evidence(directory).read((0, 0))
    path = directory / 'model-starts.jsonl'
    starts = [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []
    calls, unattributed = attribute_calls(states, starts, aggregate)
    report = {'version': 1, 'verified_at': dt.datetime.now(dt.timezone.utc).isoformat(),
              'selected_flows': selected,
              'flows': [], 'unattributed': unattributed, 'all_call_evidence': aggregate}
    for flow in report_flows(manifest):
        if flow not in selected:
            report['flows'].append({'flow': flow, 'selected': False, 'verdict': 'not run',
                                    'ui': {'status': 'not run', 'first_failure': None},
                                    'server': {'status': 'not run', 'checks': [], 'calls': None}})
            continue
        spec = manifest['flows'][flow]
        try:
            if spec.get('seed_status') == 'seed failed':
                server = {'status': 'seed failed', 'checks': [spec['seed_error']],
                          'calls': calls.get(flow, {}).get('count')}
            else:
                if flow in errors:
                    raise ValueError(errors[flow])
                require(spec.get('seed_status', 'ready') == 'ready', 'account seeding did not finish')
                server = judge_server(flow, states[flow], spec['reference'], clock, calls[flow])
        except Exception as error:
            server = {'status': 'fail', 'checks': ['server evidence unavailable: ' + str(error)],
                      'calls': calls.get(flow, {}).get('count')}
        report['flows'].append({'flow': flow, 'selected': True, 'ui': ui[flow], 'server': server,
                                'verdict': combine(ui[flow], server), 'call_evidence': calls.get(flow),
                                'state': states.get(flow)})
    report['exit_status'] = exit_status(report['flows'], bool(unattributed))
    write_reports(directory, report, redactor)
    return report['exit_status']


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest='command', required=True)
    live = sub.add_parser('serve')
    live.add_argument('--fueld', required=True)
    live.add_argument('--run-dir', required=True)
    live.add_argument('--utc-offset', required=True)
    live.add_argument('--port', type=int, default=8897)
    live.add_argument('--listen-host', default='127.0.0.1')
    live.add_argument('--photo', default='p05')
    live.add_argument('--max-minutes', type=float, default=90)
    live.add_argument('--extra-config', action='append', default=[])
    live.add_argument('--unified', action='store_true')
    live.add_argument('--keep-going', action='store_true', help='record seed failures and seed remaining flows')
    live.add_argument('--codex-home', default='/home/johannes/.codex-olli')
    live.add_argument('--codex-bin', default='/home/johannes/.local/bin/codex')
    live.add_argument('--model', default='gpt-6-astra')
    live.add_argument('--effort', choices=('low', 'medium', 'high'), default='low')
    live.add_argument('--pace', type=float, default=20)
    live.add_argument('--lease', default='/home/johannes/work/swarm/tmp/fuel-model-lease.json')
    live.add_argument('--apple-test-key', default='/home/johannes/work/fuel-gemini-eval/inst/apple-test-key.pem')
    env = sub.add_parser('env')
    env.add_argument('--run-dir', required=True)
    check = sub.add_parser('verify')
    check.add_argument('--run-dir', required=True)
    check.add_argument('--ui-log', required=True)
    for command in (live, env, check):
        command.add_argument('--flows', action='append', help='comma-separated flow IDs; may be repeated')
    args = parser.parse_args(argv)
    redactor = Redactor()
    os.umask(0o077)
    try:
        if args.command == 'serve':
            return serve(args, redactor)
        if args.command == 'verify':
            return verify(args, redactor)
        require(not sys.stdout.isatty(), 'env refuses a terminal; credentials require a pipe')
        secrets, manifest = load_run(run_directory(args.run_dir), redactor)
        selected = select_flows(args.flows, run_flows(manifest))
        emit_env(secrets, manifest['unified'], sys.stdout, selected)
        return 0
    except (Exception, KeyboardInterrupt) as error:
        print(redactor.text(type(error).__name__ + ': ' + str(error)), file=sys.stderr)
        return 2


if __name__ == '__main__':
    sys.exit(main())
