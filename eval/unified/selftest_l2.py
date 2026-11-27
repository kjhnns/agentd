#!/usr/bin/env python3
"""Test Level 2 without sockets, a server process or a model."""
import copy
import datetime as dt
import io
import json
import os
from pathlib import Path
import shlex
import sqlite3
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True
import l2


def clock():
    return l2.scenario_clock('+01:00', now=lambda: dt.datetime(2026, 11, 27, 12, tzinfo=dt.timezone.utc))


def item(name, identity='food-1', day='today', hour='12:30:00', grams=250):
    return {'item': name, 'item_id': identity, 'row_key': identity, 'version': 'version-' + identity,
            'portion_g': grams, 'macros': {'kcal': 150},
            'eaten_at': clock().dates[day] + 'T' + hour + '+01:00'}


def turn(identity='turn-1', text='Food', start=10, end=15, attempts=1):
    return {'id': identity, 'state': 'committed', 'backend': 'codex', 'profile': 'minimum',
            'accepted_at': f'2026-11-27T12:00:{start:02d}+00:00',
            'updated_at': f'2026-11-27T12:00:{end:02d}+00:00', 'metadata': {},
            'receipt': {'entry': {'user_text': text}, 'execution': {'attempts': attempts}},
            'repair': {'verified': False}}


def passing(flow):
    state = {'days': {d: {'items': []} for d in ('today', 'yesterday', 'day_minus_2')},
             'goals': None, 'buttons': {'pinned': [], 'suggested': []}, 'feed': [],
             'turns': [], 'events': [], 'entries': {}, 'metadata': {}}
    reference = []
    calls = {'count': 0 if flow == 'L2-08' else 1, 'turns': {}, 'errors': []}
    if flow != 'L2-08':
        state['turns'] = [turn()]
        state['feed'] = [{'role': 'user', 'entry_id': 'turn-1', 'text': 'Food', 'photo_ids': []}]
        state['entries']['turn-1'] = {'status': 'done', 'photo_ids': [], 'blocks': []}
        calls['turns'] = {'turn-1': [{}]}
    today = state['days']['today']['items']
    if flow == 'L2-02':
        today.extend([item('Banana'), item('Caffè', 'coffee')])
    elif flow == 'L2-03':
        today.append(item('Pasta'))
        state['entries']['turn-1']['photo_ids'] = ['photo-stored']
        state['feed'][0].update(text='', photo_ids=['photo-stored'])
    elif flow == 'L2-06':
        today.append(item(l2.SANDWICH, 'sandwich'))
        for row in [today[0]] + [item('Pizza ' + str(n), 'pizza-' + str(n), hour='13:30:00') for n in range(13)]:
            reference.append(l2.item_reference(row, clock().dates['today'], clock()))
        state['days']['yesterday']['items'] = [item(r['item'], 'new-' + r['id'], day='yesterday', hour=r['time']) for r in reference[1:]]
        state['events'] = [{'t': 'protocol_pending', 'pending': {'id': 'pending-1', 'receipt': {'turn_id': 'turn-1', 'changes': [{'kind': 'move'}]}}},
                           {'t': 'protocol_pending', 'pending': {'id': 'pending-1', 'consumed': True}}]
        move = turn('move-1', '', start=20, end=21, attempts=0)
        move['receipt']['changes'] = [{'kind': 'move'}]
        state['turns'].append(move)
        state['entries']['move-1'] = {'status': 'done', 'blocks': [{'type': 'undo', 'turn_id': 'move-1'}]}
    elif flow == 'L2-07':
        state['feed'][0]['text'] = '200 g skyr'
        reverted = turn('revert-1', '', start=20, end=21, attempts=0)
        reverted['receipt']['reverted_turn_id'] = 'turn-1'
        state['turns'].append(reverted)
        state['entries']['revert-1'] = {'status': 'done'}
    elif flow == 'L2-08':
        today.append(item('Skyr'))
        state['buttons']['pinned'] = [{'key': 'skyr'}]
    elif flow == 'L2-09':
        today.append(item('Apple', grams=150))
        state['feed'][0]['text'] = 'One apple'
    return state, reference, calls


class FakeSeedAPI:
    def __init__(self):
        self.days = {date: [] for date in clock().dates.values()}
        self.requests = []
        self.serial = 0

    def __call__(self, method, path, body=None):
        self.requests.append((method, path, copy.deepcopy(body)))
        if method == 'POST' and path == '/fuel/items':
            for row in body['items']:
                self.serial += 1
                value = item(row['item'], 'seed-' + str(self.serial), grams=row['portion_g'])
                value['eaten_at'] = body['day'] + 'T' + body['time'] + ':00+01:00'
                value['macros'] = {k: v for k, v in row.items() if k in
                                   ('kcal', 'protein_g', 'carbs_g', 'net_carbs_g', 'fat_g', 'sat_fat_g', 'fiber_g')}
                self.days[body['day']].append(value)
            return {}
        if path.startswith('/fuel/day?date='):
            date = path.split('=')[1]
            return {'date': date, 'items': self.days[date]}
        if path == '/fuel/goals':
            return {'goals': None}
        if path == '/fuel/buttons':
            return {'suggested': [{'key': 'skyr', 'item': 'Skyr', 'portion_g': 250}], 'pinned': []}
        raise AssertionError((method, path))


class Level2Tests(unittest.TestCase):
    def test_flow_selection(self):
        self.assertEqual(l2.select_flows(None, l2.BASE), list(l2.BASE))
        self.assertEqual(l2.select_flows(['L2-03,L2-02', 'L2-09', 'L2-02'], l2.BASE),
                         ['L2-03', 'L2-02', 'L2-09'])
        self.assertEqual(l2.select_flows(['L2-10m'], l2.BASE + l2.RESERVED), ['L2-10m'])
        for selection in ([], [''], ['L2-02,'], ['L2-99'], ['L2-01'], ['L2-02 L2-03']):
            with self.subTest(selection=selection), self.assertRaises(ValueError):
                l2.select_flows(selection, l2.BASE)
        rows = [{'selected': True, 'verdict': 'pass'}, {'selected': False, 'verdict': 'not run'}]
        self.assertEqual(l2.exit_status(rows), 0)
        self.assertEqual(l2.exit_status([{'verdict': 'seed failed'}, {'verdict': 'incomplete'}]), 1)
        self.assertEqual(l2.combine({'status': 'pass'}, {'status': 'seed failed'}), 'seed failed')

    def test_listen_hosts(self):
        for host in ('127.0.0.1', '100.64.0.0', '100.120.65.8', '100.127.255.255'):
            self.assertEqual(l2.listen_host(host), host)
        for host in ('0.0.0.0', 'localhost', '127.0.0.2', '192.168.1.1', '100.63.255.255',
                     '100.128.0.0', '::1', '::ffff:100.64.0.1', '100.64.0.1:8897', '1.2.3.4'):
            with self.subTest(host=host), self.assertRaises(ValueError):
                l2.listen_host(host)

    def test_midnight_and_offsets(self):
        for stamp, allowed in [('23:14:59', True), ('23:15:00', False), ('23:59:59', False),
                               ('00:00:00', False), ('00:14:59', False), ('00:15:00', True)]:
            local = dt.datetime.fromisoformat('2026-11-27T' + stamp + '+01:00')
            c = l2.scenario_clock('+01:00', now=lambda: local.astimezone(dt.timezone.utc))
            with self.subTest(stamp=stamp):
                if allowed:
                    l2.check_start(c)
                else:
                    with self.assertRaises(ValueError):
                        l2.check_start(c)
        instant = dt.datetime(2026, 11, 27, 23, 55, tzinfo=dt.timezone.utc)
        c = l2.scenario_clock('+05:30', now=lambda: instant)
        self.assertEqual(c.dates['today'], '2026-11-28')
        self.assertEqual(c.dates['yesterday'], '2026-11-27')
        self.assertTrue(c.local_time().endswith('+05:30'))
        self.assertEqual(l2.scenario_clock('-03:30', now=lambda: instant).dates['today'], '2026-11-27')
        for offset in ('+14:30', '+15:00', 'UTC', '+01', '+01:60'):
            with self.assertRaises(Exception):
                l2.scenario_clock(offset)

    def test_ui_parser(self):
        ui = l2.parse_ui('noise\nL2_STEP L2-02 type ok\nL2_RESULT L2-02 pass\n'
                         'L2_STEP L2-03 upload fail image did not appear in feed\n'
                         'L2_RESULT L2-03 pass\nL2_STEP L2-06 move ok\n'
                         'L2_RESULT L2-07 pass\nL2_RESULT L2-07 pass\n'
                         'prefix L2_RESULT L2-08 pass\nL2_RESULT L2-09 fail\n', l2.BASE)
        self.assertEqual(ui['L2-02']['status'], 'pass')
        self.assertEqual(ui['L2-03']['status'], 'fail')
        self.assertEqual(ui['L2-03']['steps'][0]['reason'], 'image did not appear in feed')
        self.assertEqual(ui['L2-06']['status'], 'incomplete')
        self.assertEqual(ui['L2-07']['first_failure'], 'duplicate L2_RESULT')
        self.assertEqual(ui['L2-08']['status'], 'incomplete')
        self.assertEqual(ui['L2-09']['status'], 'fail')
        self.assertEqual(l2.parse_ui('L2_STEP L2-02 x fail no result', l2.BASE)['L2-02']['status'], 'incomplete')

    def judge(self, flow, state, reference, calls):
        return l2.judge_server(flow, state, reference, clock(), calls)

    def test_all_passing_states(self):
        for flow in l2.BASE:
            with self.subTest(flow=flow):
                result = self.judge(flow, *passing(flow))
                self.assertEqual(result['status'], 'pass', result)

    def test_two_failures_per_flow(self):
        mutations = {
            'L2-02': [lambda s: s['days']['today']['items'].pop(), lambda s: s.update(goals={})],
            'L2-03': [lambda s: s['days']['today']['items'].clear(), lambda s: s['entries']['turn-1'].update(photo_ids=[])],
            'L2-06': [lambda s: s['days']['yesterday']['items'].pop(),
                      lambda s: s['days']['yesterday']['items'][0].update(eaten_at='2026-11-26T14:30:00+01:00'),
                      lambda s: s['days']['today']['items'].append(item('Pizza', 'extra'))],
            'L2-07': [lambda s: s['days']['today']['items'].append(item('Skyr')),
                      lambda s: s['turns'].append(copy.deepcopy(s['turns'][-1]))],
            'L2-08': [lambda s: s['days']['today']['items'][0].update(portion_g=200),
                      lambda s: s['buttons']['pinned'].clear()],
            'L2-09': [lambda s: s['feed'].append(copy.deepcopy(s['feed'][0])),
                      lambda s: s['days']['today']['items'].append(item('Apple', 'extra'))]}
        for flow, edits in mutations.items():
            for index, edit in enumerate(edits):
                state, reference, calls = passing(flow)
                edit(state)
                with self.subTest(flow=flow, mutation=index):
                    self.assertEqual(self.judge(flow, state, reference, calls)['status'], 'fail')

    def test_failed_entries_turns_repair_and_zero_calls(self):
        for flow in l2.BASE:
            state, reference, calls = passing(flow)
            state['entries']['failure'] = {'status': 'failed'}
            self.assertEqual(self.judge(flow, state, reference, calls)['status'], 'fail')
        state, reference, calls = passing('L2-02')
        state['turns'].append(turn('second'))
        state['feed'].append({'role': 'user', 'text': 'Another food', 'entry_id': 'second'})
        self.assertEqual(self.judge('L2-02', state, reference, calls)['status'], 'fail')
        state, reference, calls = passing('L2-02')
        calls['count'] = 2
        self.assertEqual(self.judge('L2-02', state, reference, calls)['status'], 'fail')
        calls['turns']['turn-1'].append({})
        state['turns'][0]['repair']['verified'] = True
        result = self.judge('L2-02', state, reference, calls)
        self.assertEqual(result['status'], 'pass')
        self.assertEqual(result['call_status'], 'repaired')
        state, reference, calls = passing('L2-08')
        calls['count'] = 1
        self.assertEqual(self.judge('L2-08', state, reference, calls)['status'], 'fail')

    def test_move_evidence_missing(self):
        for mutation in ('confirm', 'undo'):
            state, reference, calls = passing('L2-06')
            if mutation == 'confirm':
                state['events'].pop()
            else:
                state['entries']['move-1']['blocks'] = []
            self.assertEqual(self.judge('L2-06', state, reference, calls)['status'], 'fail')

    def test_move_identity_without_versions(self):
        state, reference, calls = passing('L2-06')
        for row in reference:
            row['version'] = None
        for day in state['days'].values():
            for row in day['items']:
                row.update(item_id='replacement-' + row['item_id'], version=None)
        state['days']['yesterday']['items'].reverse()
        self.assertEqual(self.judge('L2-06', state, reference, calls)['status'], 'pass')
        without_ids = copy.deepcopy(state)
        for day in without_ids['days'].values():
            for row in day['items']:
                row.pop('item_id')
                row.pop('row_key')
        self.assertEqual(self.judge('L2-06', without_ids, reference, calls)['status'], 'pass')
        for day, field, value in [('today', 'item', 'Different sandwich'), ('today', 'portion_g', 999),
                                  ('today', 'kcal', 999), ('yesterday', 'portion_g', 999),
                                  ('yesterday', 'kcal', 999)]:
            changed = copy.deepcopy(state)
            row = changed['days'][day]['items'][0]
            (row['macros'] if field == 'kcal' else row)[field] = value
            with self.subTest(day=day, field=field):
                self.assertEqual(self.judge('L2-06', changed, reference, calls)['status'], 'fail')
        changed = copy.deepcopy(state)
        changed['days']['yesterday']['items'][0] = copy.deepcopy(changed['days']['yesterday']['items'][1])
        self.assertEqual(self.judge('L2-06', changed, reference, calls)['status'], 'fail')

    def test_revert_and_replay_do_not_bind_food_ids(self):
        for flow in ('L2-07', 'L2-09'):
            state, reference, calls = passing(flow)
            state['turns'][0]['receipt']['entry']['item_ids'] = ['original-item']
            if flow == 'L2-07':
                state['turns'][1]['receipt']['entry']['item_ids'] = ['recreated-item']
            else:
                state['days']['today']['items'][0]['item_id'] = 'recreated-item'
            self.assertEqual(self.judge(flow, state, reference, calls)['status'], 'pass')

    def test_seed_clock_defect_still_fails(self):
        api = FakeSeedAPI()
        def broken(method, path, body=None):
            result = api(method, path, body)
            if method == 'GET' and path.startswith('/fuel/day'):
                result = copy.deepcopy(result)
                for row in result['items']:
                    row['eaten_at'] = row['eaten_at'].replace('+01:00', 'Z')
            return result
        with self.assertRaisesRegex(ValueError, '^L2-06: seed clock differs$'):
            l2.seed_flow('L2-06', broken, clock())

    def test_verdicts(self):
        for ui in ('pass', 'fail', 'incomplete'):
            for server in ('pass', 'fail', 'incomplete'):
                expected = 'incomplete' if 'incomplete' in (ui, server) else 'pass' if ui == server == 'pass' else 'fail'
                self.assertEqual(l2.combine({'status': ui}, {'status': server}), expected)
        self.assertEqual(l2.combine({'status': 'pass'}, {'status': 'pass', 'call_status': 'repaired'}), 'repaired')
        for verdict, code in [('pass', 0), ('repaired', 0), ('fail', 1), ('incomplete', 2)]:
            self.assertEqual(l2.exit_status([{'verdict': verdict}]), code)
        self.assertEqual(l2.exit_status([{'verdict': 'pass'}], True), 1)
        for flow in l2.RESERVED:
            self.assertEqual(self.judge(flow, {}, [], {'count': 0})['status'], 'incomplete')

    def test_seeds_and_references(self):
        for flow in l2.BASE + l2.RESERVED:
            api = FakeSeedAPI()
            result = l2.seed_flow(flow, api, clock())
            self.assertEqual(len(result['reference']), 14 if flow == 'L2-06' else 4 if flow == 'L2-08' else 0)
            self.assertTrue(all(r['id'] and r['version'] and r['time'] and r['date'] for r in result['reference']))
            self.assertFalse(any(method == 'PUT' for method, _, _ in api.requests))
            if flow == 'L2-06':
                self.assertEqual({r['time'] for r in result['reference']}, {'08:00:00', '12:30:00', '13:30:00'})
                self.assertEqual(next(r['time'] for r in result['reference'] if r['item'] == l2.SANDWICH), '12:30:00')
                self.assertFalse(api.days[clock().dates['yesterday']])
            if flow == 'L2-08':
                self.assertFalse(api.days[clock().dates['today']])
                self.assertEqual(sum(r['item'] == 'Skyr' for r in result['reference']), 2)

    def test_env_and_terminal_refusal(self):
        secrets = {'server_url': 'http://100.120.65.8:8897', 'tokens': {'L2-02': "secret ' $() ` value", 'L2-10m': 'private'},
                   'photo': {'sha256': 'abc', 'path': '/server/photo'}}
        terminal = mock.Mock()
        terminal.isatty.return_value = True
        with self.assertRaisesRegex(ValueError, 'terminal'):
            l2.emit_env(secrets, False, terminal)
        terminal.write.assert_not_called()
        for unified in (False, True):
            output = io.StringIO()
            l2.emit_env(secrets, unified, output)
            lines = output.getvalue().splitlines()
            values = dict(shlex.split(line)[0].split('=', 1) for line in lines)
            self.assertEqual(values['FUEL_L2_TOKEN_02'], secrets['tokens']['L2-02'])
            self.assertEqual(values['FUEL_L2_TOKEN_10M'], 'private')
            self.assertEqual(values['FUEL_L2_REQUIRE'], '1')
            self.assertEqual('FUEL_L2_UNIFIED' in values, unified)
            self.assertNotIn('FUEL_L2_PHOTO', values)
        output = io.StringIO()
        l2.emit_env(secrets, True, output, ['L2-10m'])
        self.assertNotIn('FUEL_L2_TOKEN_02', output.getvalue())
        self.assertNotIn(secrets['tokens']['L2-02'], output.getvalue())
        self.assertIn('FUEL_L2_TOKEN_10M=private', output.getvalue())

    def test_private_secrets_and_redacted_artifacts(self):
        with tempfile.TemporaryDirectory(dir=l2.HERE, prefix='.l2-test-') as temp:
            directory = Path(temp)
            secret = 'test-credential-with-long-unique-value'
            redactor = l2.Redactor()
            redactor.add(secret)
            secret_path = directory / 'l2-secrets.json'
            old_mask = os.umask(0)
            try:
                l2.write_secrets(secret_path, {'tokens': {'L2-02': secret}})
            finally:
                os.umask(old_mask)
            self.assertEqual(secret_path.stat().st_mode & 0o777, 0o600)
            self.assertIn(secret, secret_path.read_text())
            with self.assertRaises(FileExistsError):
                l2.write_secrets(secret_path, {})
            l2.write_json(directory / 'l2-manifest.json', {'flows': {'L2-02': {'seed': secret}}, 'token': secret}, redactor)
            report = {'flows': [{'flow': 'L2-02', 'ui': {'status': 'fail', 'first_failure': secret},
                                 'server': {'status': 'fail', 'checks': [secret], 'calls': 1},
                                 'verdict': 'fail', 'state': {'text': secret, 'authorization': 'Bearer ' + secret}}],
                      'unattributed': []}
            l2.write_reports(directory, report, redactor)
            for name in ('l2-manifest.json', 'l2-report.json', 'l2-report.txt'):
                raw = (directory / name).read_text()
                self.assertNotIn(secret, raw)
                self.assertEqual(redactor.text(raw), raw)

    def test_call_attribution_and_latency(self):
        state, _, _ = passing('L2-02')
        start = l2.epoch('2026-11-27T12:00:11+00:00')
        event = {'queued': start, 'started': start + 2, 'queue_wait': 2, 'pid': 123}
        aggregate = {'model_calls': 1, 'calls': [{'class': 'ok', 'duration': 4}]}
        calls, unknown = l2.attribute_calls({'L2-02': state}, [event], aggregate)
        self.assertFalse(unknown)
        self.assertFalse(calls['L2-02']['errors'])
        self.assertEqual(calls['L2-02']['count'], 1)
        self.assertEqual(calls['L2-02']['latency'][0]['pacing_wait'], 2)
        self.assertEqual(calls['L2-02']['latency'][0]['model_latency'], 2)
        self.assertEqual(calls['L2-02']['latency'][0]['server_turn_seconds'], 5)
        for states, events, total in [({'L2-02': state, 'L2-03': copy.deepcopy(state)}, [event], aggregate),
                                     ({'L2-02': state}, [dict(event, started=start + 100)], aggregate),
                                     ({'L2-02': state}, [event], dict(aggregate, calls=[]))]:
            calls, unknown = l2.attribute_calls(states, events, total)
            self.assertTrue(unknown)
            self.assertTrue(calls['L2-02']['errors'])
        state['turns'][0]['receipt']['execution']['attempts'] = 2
        calls, _ = l2.attribute_calls({'L2-02': state}, [event], aggregate)
        self.assertTrue(calls['L2-02']['errors'])

    def test_read_only_inspector(self):
        with tempfile.TemporaryDirectory(dir=l2.HERE, prefix='.l2-test-') as temp:
            directory = Path(temp)
            account = directory / 'account-123'
            account.mkdir()
            path = account / 'fuel.sqlite'
            db = sqlite3.connect(path)
            db.executescript('''
                CREATE TABLE turns(id,state,backend,profile,accepted_at,updated_at,metadata,failure);
                CREATE TABLE turn_receipts(turn_id,outcome);
                CREATE TABLE local_events(seq,stream,payload);
                CREATE TABLE plans(id,items,consumed_at,created_at);
                CREATE TABLE store_metadata(key,value);
            ''')
            row = turn()
            db.execute('INSERT INTO turns VALUES(?,?,?,?,?,?,?,?)',
                       (row['id'], row['state'], row['backend'], row['profile'], row['accepted_at'], row['updated_at'], '{}', None))
            db.execute('INSERT INTO turn_receipts VALUES(?,?)', (row['id'], json.dumps(row['receipt'])))
            db.execute('INSERT INTO local_events VALUES(?,?,?)', (1, 'journal', '{"t":"protocol_pending","pending":{"id":"p"}}'))
            db.commit()
            db.close()
            before = path.read_bytes()
            inspector = l2.L2Inspector(directory, 'account-123')
            turns, events = inspector.history()
            self.assertEqual(turns[0]['id'], 'turn-1')
            self.assertEqual(events[0]['pending']['id'], 'p')
            self.assertEqual(inspector.read()['consumer.onboarding/1'], None)
            self.assertEqual(path.read_bytes(), before)

    def test_new_run_directory(self):
        with tempfile.TemporaryDirectory(dir=l2.HERE, prefix='.l2-test-') as temp:
            with mock.patch.object(l2, 'HERE', Path(temp)):
                path = Path(temp) / 'runs' / 'example'
                l2.run_directory(path, new=True)
                self.assertEqual(path.stat().st_mode & 0o777, 0o700)
                self.assertTrue((path / 'TEST_INSTANCE').is_file())
                self.assertEqual(l2.run_directory(path), path)
                with self.assertRaises(FileExistsError):
                    l2.run_directory(path, new=True)
                with self.assertRaises(ValueError):
                    l2.run_directory(Path(temp) / 'outside', new=True)

    def test_serve_orchestration(self):
        instances = []
        expected_flows = l2.BASE + l2.RESERVED
        failing_flow = None
        class FakeInstance:
            def __init__(self, binary, config, directory, env, redactor):
                self.created, self.started, self.stopped = [], False, False
                self.process = None
                self.redactor = redactor
                instances.append(self)

            def create_account(self):
                self.assert_stopped()
                identity = 'account-' + str(len(self.created))
                value = {'account_id': identity, 'token': 'private-test-' + identity}
                self.redactor.add(value['token'])
                self.created.append(value)
                return value

            def assert_stopped(self):
                if self.started:
                    raise AssertionError('account created after server startup')

            def start(self, api):
                if len(self.created) != len(expected_flows):
                    raise AssertionError('wrong accounts created before startup')
                self.started = True
                self.process = mock.Mock()
                self.process.poll.return_value = None

            def stop(self):
                self.stopped = True
                self.process = None

        def seed(flow, api, c):
            self.assertTrue(instances[-1].started)
            if flow == failing_flow:
                raise ValueError('seed clock differs; ' + instances[-1].created[0]['token'])
            return {'seeds': [], 'reference': [], 'version_evidence': 'available'}

        with tempfile.TemporaryDirectory(dir=l2.HERE, prefix='.l2-test-') as temp:
            root = Path(temp)
            for name in ('fueld', 'codex', 'apple', 'photo'):
                (root / name).write_text('test-' + name)
            photo = {'path': str(root / 'photo'), 'sha256': l2.digest(root / 'photo')}
            (root / 'fixtures.json').write_text(json.dumps({'media': {'p05': photo}}))
            output = io.StringIO()
            with mock.patch.object(l2, 'HERE', root), mock.patch.object(l2, 'Instance', FakeInstance), \
                    mock.patch.object(l2, 'scenario_clock', return_value=clock()), \
                    mock.patch.object(l2, 'seed_flow', side_effect=seed) as seeded, \
                    mock.patch('sys.stdout', output):
                code = l2.main(['serve', '--fueld', str(root / 'fueld'), '--run-dir', str(root / 'runs/test'),
                                '--utc-offset', '+01:00', '--listen-host', '100.120.65.8', '--unified',
                                '--max-minutes', '0.003', '--codex-bin', str(root / 'codex'),
                                '--apple-test-key', str(root / 'apple')])
            self.assertEqual(code, 0)
            self.assertEqual(output.getvalue(), 'L2_SERVER_READY http://100.120.65.8:8897\n')
            self.assertEqual(seeded.call_count, 11)
            self.assertTrue(instances[0].stopped)
            directory = root / 'runs/test'
            manifest = json.loads((directory / 'l2-manifest.json').read_text())
            self.assertEqual(manifest['config']['listen'], '100.120.65.8:8897')
            self.assertTrue(manifest['config']['unified_chat_enabled'])
            self.assertIn('listen = "100.120.65.8:8897"', (directory / 'config.toml').read_text())
            self.assertEqual(manifest['config_sha256'], l2.digest(directory / 'config.toml'))
            self.assertEqual((directory / 'l2-secrets.json').stat().st_mode & 0o777, 0o600)
            for account in instances[0].created:
                self.assertNotIn(account['token'], (directory / 'l2-manifest.json').read_text())
            for name, flow_args, selected, keep_going, failure in [
                    ('selected', ['--flows', 'L2-03'], ['L2-03'], False, None),
                    ('continue', ['--flows', 'L2-06,L2-03', '--flows', 'L2-09'],
                     ['L2-06', 'L2-03', 'L2-09'], True, 'L2-06'),
                    ('stop', ['--flows', 'L2-06,L2-03'], ['L2-06', 'L2-03'], False, 'L2-06')]:
                expected_flows, failing_flow = selected, failure
                output, errors = io.StringIO(), io.StringIO()
                directory = root / 'runs' / name
                with self.subTest(name=name), mock.patch.object(l2, 'HERE', root), \
                        mock.patch.object(l2, 'Instance', FakeInstance), \
                        mock.patch.object(l2, 'scenario_clock', return_value=clock()), \
                        mock.patch.object(l2, 'seed_flow', side_effect=seed) as seeded, \
                        mock.patch('sys.stdout', output), mock.patch('sys.stderr', errors):
                    code = l2.main(['serve', '--fueld', str(root / 'fueld'), '--run-dir', str(directory),
                                    '--utc-offset', '+01:00', '--max-minutes', '0.003',
                                    '--codex-bin', str(root / 'codex'), '--apple-test-key', str(root / 'apple')]
                                   + flow_args + (['--keep-going'] if keep_going else []))
                    self.assertEqual(code, 2 if failure and not keep_going else 0)
                    manifest = json.loads((directory / 'l2-manifest.json').read_text())
                    self.assertEqual(manifest['selected_flows'], selected)
                    self.assertEqual(list(manifest['flows']), selected)
                    self.assertEqual(len(instances[-1].created), len(selected))
                    self.assertTrue(instances[-1].stopped)
                    if failure:
                        self.assertEqual(manifest['flows'][failure]['seed_status'], 'seed failed')
                        self.assertIn(failure + ': seed failed:', errors.getvalue())
                        self.assertNotIn(instances[-1].created[0]['token'], errors.getvalue())
                        self.assertNotIn(instances[-1].created[0]['token'], json.dumps(manifest))
                    if failure and not keep_going:
                        self.assertEqual(seeded.call_count, 1)
                        self.assertEqual(manifest['flows']['L2-03']['seed_status'], 'pending')
                        self.assertNotIn('L2_SERVER_READY', output.getvalue())
                    else:
                        self.assertEqual(seeded.call_count, len(selected))
                        self.assertEqual(manifest['flows']['L2-03']['seed_status'], 'ready')
                        secret = json.loads((directory / 'l2-secrets.json').read_text())
                        self.assertEqual(set(secret['tokens']), set(selected))
                        env_output = io.StringIO()
                        with mock.patch('sys.stdout', env_output):
                            self.assertEqual(l2.main(['env', '--run-dir', str(directory), '--flows', 'L2-03']), 0)
                        self.assertIn('FUEL_L2_TOKEN_03=', env_output.getvalue())
                        self.assertNotIn('FUEL_L2_TOKEN_06=', env_output.getvalue())
                        self.assertNotIn('FUEL_L2_TOKEN_09=', env_output.getvalue())

    def test_verify_orchestration(self):
        with tempfile.TemporaryDirectory(dir=l2.HERE, prefix='.l2-test-') as temp:
            root = Path(temp)
            with mock.patch.object(l2, 'HERE', root):
                directory = l2.run_directory(root / 'runs/test', new=True)
                (directory / 'config.toml').write_text('test config')
                manifest = {'utc_offset': '+01:00', 'dates': clock().dates, 'unified': False,
                            'config_sha256': l2.digest(directory / 'config.toml'), 'flows': {}}
                states, events, lines, tokens = [], [], [], {}
                for index, flow in enumerate(l2.BASE):
                    state, reference, _ = passing(flow)
                    for t in state['turns']:
                        for key in ('accepted_at', 'updated_at'):
                            t[key] = (dt.datetime.fromisoformat(t[key]) + dt.timedelta(minutes=index)).isoformat()
                    if flow != 'L2-08':
                        start = l2.epoch(state['turns'][0]['accepted_at']) + 1
                        events.append({'queued': start, 'started': start + 2, 'queue_wait': 2})
                        lines.append('fuel: codex class=ok exit=0 duration=4s queue=0 oldest_wait=0s')
                    states.append(state)
                    tokens[flow] = 'private-' + flow
                    manifest['flows'][flow] = {'account_id': flow, 'reference': reference}
                l2.write_json(directory / 'l2-manifest.json', manifest)
                l2.write_secrets(directory / 'l2-secrets.json', {'tokens': tokens, 'server_url': 'http://127.0.0.1:8897',
                                                               'photo': {'sha256': 'test'}})
                (directory / 'instance.log').write_text('\n'.join(lines))
                events_path = directory / 'model-starts.jsonl'
                events_path.write_text('\n'.join(json.dumps(e) for e in events))
                log = directory / 'ui.log'
                log.write_text('\n'.join('L2_RESULT ' + flow + ' pass' for flow in l2.BASE))
                def transport(url, token, fixtures, timeout):
                    client = mock.Mock()
                    client.request.return_value = (200, {'account_id': token.removeprefix('private-')})
                    return client
                def history(inspector):
                    return copy.deepcopy(states[l2.BASE.index(inspector.account_id)]['turns']), []
                def collected(api, c, inspector):
                    return copy.deepcopy(states[l2.BASE.index(inspector.account_id)])
                def verify(flow_args=None):
                    with mock.patch.object(l2, 'Transport', side_effect=transport), \
                            mock.patch.object(l2, 'collect_state', side_effect=collected), \
                            mock.patch.object(l2.L2Inspector, 'history', history), \
                            mock.patch.object(l2, 'scenario_clock', return_value=clock()):
                        return l2.main(['verify', '--run-dir', str(directory), '--ui-log', str(log)] + (flow_args or []))
                self.assertEqual(verify(), 0)
                for name in ('l2-report.json', 'l2-report.txt'):
                    for token in tokens.values():
                        self.assertNotIn(token, (directory / name).read_text())
                self.assertEqual(len((directory / 'l2-report.txt').read_text().splitlines()), 6)
                states[1]['days']['today']['items'] = []
                states[1]['turns'][0]['receipt']['execution']['attempts'] = 99
                log.write_text('L2_RESULT L2-02 pass\nL2_RESULT L2-03 fail')
                with mock.patch.object(l2, 'judge_server', wraps=l2.judge_server) as judge:
                    self.assertEqual(verify(['--flows', 'L2-02']), 0)
                    self.assertEqual([c.args[0] for c in judge.call_args_list], ['L2-02'])
                report = json.loads((directory / 'l2-report.json').read_text())
                self.assertEqual(report['selected_flows'], ['L2-02'])
                for row in report['flows'][1:]:
                    self.assertEqual(row['verdict'], 'not run')
                    self.assertEqual(row['server']['status'], 'not run')
                    self.assertEqual(row['ui']['status'], 'not run')
                manifest['flows']['L2-02'].update(seed_status='seed failed', seed_error='L2-02: seed failed: readback')
                l2.write_json(directory / 'l2-manifest.json', manifest)
                self.assertEqual(verify(['--flows', 'L2-02']), 1)
                report = json.loads((directory / 'l2-report.json').read_text())
                self.assertEqual(report['flows'][0]['verdict'], 'seed failed')
                manifest['flows']['L2-02']['seed_status'] = 'ready'
                l2.write_json(directory / 'l2-manifest.json', manifest)
                states[1] = passing('L2-03')[0]
                for t in states[1]['turns']:
                    for key in ('accepted_at', 'updated_at'):
                        t[key] = (dt.datetime.fromisoformat(t[key]) + dt.timedelta(minutes=1)).isoformat()
                log.write_text('L2_RESULT L2-02 pass')
                self.assertEqual(verify(), 2)
                events_path.write_text(events_path.read_text() + '\n' + json.dumps(
                    {'queued': 1, 'started': 2, 'queue_wait': 1}))
                with mock.patch.object(l2.Evidence, 'read', return_value={
                        'model_calls': 6, 'calls': [{'class': 'ok', 'duration': 4}] * 6}):
                    self.assertEqual(verify(), 1)
                manifest.update(selected_flows=['L2-03'], available_flows=list(l2.BASE),
                                flows={'L2-03': manifest['flows']['L2-03']})
                l2.write_json(directory / 'l2-manifest.json', manifest)
                secrets_path = directory / 'l2-secrets.json'
                secrets = json.loads(secrets_path.read_text())
                secrets['tokens'] = {'L2-03': tokens['L2-03']}
                l2.write_json(secrets_path, secrets)
                events_path.write_text(json.dumps(events[1]))
                (directory / 'instance.log').write_text(lines[1])
                log.write_text('L2_RESULT L2-03 pass')
                self.assertEqual(verify(), 0)
                report = json.loads((directory / 'l2-report.json').read_text())
                self.assertEqual(report['selected_flows'], ['L2-03'])
                self.assertEqual({r['flow']: r['verdict'] for r in report['flows']},
                                 {flow: 'pass' if flow == 'L2-03' else 'not run' for flow in l2.BASE})
                with mock.patch('sys.stderr', io.StringIO()):
                    self.assertEqual(verify(['--flows', 'L2-02']), 2)

    def test_collect_state_paginates_and_reads_entries(self):
        requests = []
        def request(method, path, body=None):
            requests.append((method, path))
            if path.startswith('/fuel/day'):
                return 200, {'date': path.split('=')[1], 'items': []}
            if path == '/fuel/feed?limit=100':
                return 200, {'items': [{'entry_id': 'entry-2'}], 'next_before': '2'}
            if path == '/fuel/feed?limit=100&before=2':
                return 200, {'items': [{'entry_id': 'entry-1'}], 'next_before': None}
            if path.startswith('/fuel/entry/'):
                return 200, {'status': 'done'}
            if path == '/fuel/goals':
                return 200, {'goals': None}
            if path == '/fuel/buttons':
                return 200, {'pinned': [], 'suggested': []}
            raise AssertionError(path)
        client = mock.Mock()
        client.request.side_effect = request
        inspector = mock.Mock()
        inspector.history.return_value = ([], [])
        inspector.read.return_value = {}
        state = l2.collect_state(l2.API(client), clock(), inspector)
        self.assertEqual(set(state['entries']), {'entry-1', 'entry-2'})
        self.assertTrue(all(method == 'GET' for method, _ in requests))


if __name__ == '__main__':
    with mock.patch('socket.socket', side_effect=AssertionError('offline test opened a socket')), \
            mock.patch('subprocess.Popen', side_effect=AssertionError('offline test started a process')):
        unittest.main()
