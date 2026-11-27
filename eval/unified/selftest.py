#!/usr/bin/env python3
"""Exercise the live runner with injected in-process transports. Never bind sockets."""
import copy
from contextlib import closing
import datetime as dt
import json
import os
from pathlib import Path
import socket
import sqlite3
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True
import assertions as checks
import report
import run
import seeds

HERE = Path(__file__).resolve().parent
FIX = json.loads((HERE/'fixtures/responses.json').read_text())


class FakeClock:
    def __init__(self, value=1000):
        self.value = value
        self.sleeps = []

    def now(self):
        return self.value

    def sleep(self, seconds):
        self.sleeps.append(seconds)
        self.value += seconds


def state():
    empty = copy.deepcopy(FIX['day'])
    empty['items'] = []
    for metric in empty['snapshot']['intake']:
        metric['consumed'] = 0
    return {'days': {'today': copy.deepcopy(FIX['day']), 'yesterday': empty},
            'goals': copy.deepcopy(FIX['goals']), 'account': copy.deepcopy(FIX['account']),
            'workouts': FIX['workouts']['workouts'], 'weights': FIX['weights']['weights'],
            'metadata': {}, 'feed': {'items': []}, 'buttons': {'pinned': [], 'suggested': []}}


class FakeTransport:
    """Dispatch API requests directly to handlers with Go-shaped JSON responses."""
    def __init__(self):
        self.calls, self.requests, self.entries, self.polls = 0, [], {}, {}
        self.day = copy.deepcopy(FIX['day'])
        self.day['items'] = []
        self.goals = {'goals': None, 'revision': None, 'warnings': []}
        self.metadata = dict.fromkeys(run.Inspector.KEYS)
        self.features = ['goals', 'buttons', 'workouts', 'weights']

    def request(self, method, path, body=None, media=None):
        self.requests.append((method, path, copy.deepcopy(body), media))
        if path.startswith('/fuel/entry/'):
            cid = path.rsplit('/', 1)[1]
            if cid not in self.entries:
                return 404, {'error': {'code': 'not_found'}}
            self.polls[cid] = self.polls.get(cid, 0)+1
            if self.polls[cid] == 1:
                return 200, dict(FIX['entry_pending'], entry_id=cid)
            return 200, self.entries[cid]
        if method == 'GET':
            if path == '/fuel/account':
                return 200, dict(FIX['account'], features=self.features, has_goals=self.goals['goals'] is not None)
            if path == '/fuel/goals': return 200, copy.deepcopy(self.goals)
            if path.startswith('/fuel/day'):
                day = copy.deepcopy(self.day)
                for metric in day['snapshot']['intake']:
                    metric['consumed'] = sum(i['macros'].get(metric['key'], 0) or 0 for i in day['items'])
                if '2026-11-27' not in path:
                    day['items'] = []
                    for metric in day['snapshot']['intake']: metric['consumed'] = 0
                return 200, day
            if path.startswith('/fuel/weights'): return 200, {'weights': []}
            if path.startswith('/fuel/workouts'): return 200, {'workouts': []}
            if path.startswith('/fuel/feed'): return 200, {'items': []}
            if path.startswith('/fuel/buttons'): return 200, {'pinned': [], 'suggested': [{'key': 'skyr-key'}]}
        if method == 'PUT' and path == '/fuel/goals':
            self.goals = {'goals': body['goals'], 'revision': 'new-revision', 'warnings': []}
            return 200, {'revision': 'new-revision', 'warnings': []}
        if method == 'POST' and path == '/fuel/items':
            item = copy.deepcopy(FIX['day']['items'][0])
            item['item'] = body['items'][0]['item']
            self.day['items'].append(item)
            cid = body['client_id']
            self.entries[cid] = dict(FIX['entry_done'], entry_id=cid)
            return 200, self.entries[cid]
        if method == 'POST' and path == '/fuel/log':
            cid = body['client_id']
            if cid in self.entries:
                return 200, self.entries[cid]
            self.calls += 1
            if body['text'].startswith('Log'):
                self.day['items'].append(copy.deepcopy(FIX['day']['items'][0]))
                entry = copy.deepcopy(FIX['entry_done'])
            else:
                entry = {'status': 'done', 'blocks': [{'type': 'text', 'text': 'You can discuss goals here.'}]}
            entry['entry_id'] = cid
            self.entries[cid] = entry
            return 200, dict(FIX['entry_pending'], entry_id=cid)
        raise AssertionError('unexpected fake request: ' + method + ' ' + path)


class FakeInspector:
    def __init__(self, transport): self.transport = transport
    def read(self): return copy.deepcopy(self.transport.metadata)
    def artifacts(self, entry_id=None): return {'plans': [], 'receipt': None}


class FakeEvidence:
    def __init__(self, transport): self.transport = transport
    def mark(self): return self.transport.calls
    def read(self, mark):
        n = self.transport.calls-mark
        return {'model_calls': n, 'transport_attempts': n, 'queue_wait': 0, 'model_latency': n,
                'journal_duration': n, 'calls': [], 'failure_class': None}


class Tests(unittest.TestCase):
    def temp(self):
        temp = tempfile.TemporaryDirectory(dir=HERE, prefix='.selftest-')
        self.addCleanup(temp.cleanup)
        return Path(temp.name)

    def test_load_and_owner_order(self):
        scenarios = run.load_scenarios(HERE/'scenarios')
        self.assertGreaterEqual(len(scenarios), 45)
        self.assertEqual([x['id'] for x in scenarios[:6]], ['owner-combined-question', 'setup-with-existing-goals',
                         'owner-strength-question', 'whole-day-correction', 'owner-test', 'owner-menu'])
        self.assertEqual(scenarios[0]['turns'][0]['send']['text'], 'Can I adapt my goals here? What is my goal for kcal?')
        self.assertEqual(len(run.load_scenarios(HERE/'scenarios', ['small-talk'])), 1)
        with self.assertRaises(checks.CheckError): run.load_scenarios(HERE/'scenarios', ['missing'])

    def test_missing_expectation_and_unknown_fields_fail(self):
        for value in (None, {}, {'reply': {}}, {'items': 'unchanged', 'typo': True}):
            with self.assertRaises(checks.CheckError): checks.validate_expect(value)
        directory = self.temp()
        example = copy.deepcopy(run.load_scenarios(HERE/'scenarios', ['small-talk'])[0])
        example['turns'][0].pop('expect')
        (directory/'bad.json').write_text(json.dumps(example))
        with self.assertRaises(checks.CheckError): run.load_scenarios(directory)

    def test_pacing_shared_rolling_window(self):
        clock, path = FakeClock(), self.temp()/'lease.json'
        leases = [run.Lease(path, 0, clock.now, clock.sleep), run.Lease(path, 20, clock.now, clock.sleep)]
        starts = []
        for i in range(8):
            leases[i%2].acquire()
            starts.append(clock.now())
        self.assertEqual(starts, [1000+20*i for i in range(8)])
        self.assertTrue(all(sum(t-60 < x <= t for x in starts) <= 3 for t in starts))
        self.assertEqual(path.stat().st_mode & 0o777, 0o600)

    def test_pacing_existing_burst_and_corruption(self):
        clock, path = FakeClock(), self.temp()/'lease.json'
        path.write_text(json.dumps({'starts': [990, 991, 992]}))
        self.assertEqual(run.Lease(path, 20, clock.now, clock.sleep).acquire(), 50)
        path.write_text('broken')
        with self.assertRaises(ValueError): run.Lease(path, now=clock.now, sleep=clock.sleep).acquire()

    def test_clock_never_uses_host_zone(self):
        clock = run.ScenarioClock('-03:00', lambda: dt.datetime(2026,11,27,1,tzinfo=dt.timezone.utc))
        self.assertEqual(clock.dates['today'], '2026-11-26')
        self.assertTrue(clock.local_time().endswith('-03:00'))
        self.assertEqual(clock.zone_name, 'Etc/GMT+3')

    def test_poll_http_200_is_not_terminal(self):
        transport, clock = FakeTransport(), FakeClock()
        api = run.API(transport, clock.sleep, clock.now)
        code, entry = transport.request('POST', '/fuel/log', {'client_id': 'a', 'text': 'Test'})
        code, entry = api.finish(code, entry)
        self.assertEqual(entry['status'], 'done')
        self.assertEqual(transport.polls['a'], 2)
        self.assertEqual(clock.sleeps, [.5])

    def test_poll_timeout_and_unknown_status(self):
        clock = FakeClock()
        class Pending:
            def request(self, *args): return 200, {'status': 'pending_reconciliation'}
        with self.assertRaises(TimeoutError): run.API(Pending(), clock.sleep, clock.now, 1).finish(200, {'entry_id': 'a'})
        class Unknown:
            def request(self, *args): return 200, {'status': 'surprise'}
        with self.assertRaises(checks.CheckError): run.API(Unknown()).finish(200, {'entry_id': 'a'})

    def test_state_assertions_on_go_types(self):
        current = state()
        expect = {'nothing_written': True, 'days': {'today': {'count': 1, 'items': [{'names': ['Skyr'], 'portion_g': 250, 'kcal': 150}], 'totals': {'kcal':150}}},
                  'goals_targets': [seeds.target('protein_g',150)], 'weights': FIX['weights']['weights'],
                  'workouts': FIX['workouts']['workouts'], 'account': {'has_goals':True},
                  'reply': {'nonempty':True,'provenance':True,'max_words':20}}
        checks.check(expect, current, current, FIX['entry_done'], 1, {'forbidden':[], 'minor':None})
        broken = copy.deepcopy(current)
        broken['days']['today']['items'][0]['portion_g'] = 200
        with self.assertRaises(checks.CheckError): checks.check(expect,current,broken,FIX['entry_done'],1,{'forbidden':[]})
        with self.assertRaises(checks.CheckError): checks.check(expect,current,current,FIX['entry_done'],2,{'forbidden':[]})

    def test_every_number_checked_and_unknown_not_zero(self):
        current = state()
        checks.check_numbers('150 kcal and 27.5 g', {}, current, {})
        checks.check_numbers('１５０ kcal', {}, current, {})
        with self.assertRaises(checks.CheckError): checks.check_numbers('150 kcal and 999 g',{},current,{})
        with self.assertRaises(checks.CheckError): checks.check_numbers('½ g',{},current,{})
        self.assertNotIn(0,list(checks.numeric_values({'fiber_g':None})))
        self.assertEqual([n for _,_,n in checks.numbers('2,400 kcal and 27,5 g')],[2400,27.5])

    def test_provenance_checks_specific_source_and_coverage(self):
        current = state()
        entry = {'reply_provenance':[{'start':0,'end':3,'reference':'today.total.kcal','raw_value':150,
                                     'unit':'kcal','formatter_version':'1','source_revision':'day-a'}]}
        checks.check_numbers('150 kcal', entry, current, {})
        wrong = copy.deepcopy(entry)
        wrong['reply_provenance'][0]['reference']='today.total.protein_g'
        with self.assertRaises(checks.CheckError): checks.check_numbers('150 kcal',wrong,current,{})
        with self.assertRaises(checks.CheckError): checks.check_numbers('150 kcal plus 27.5 g',entry,current,{})
        with self.assertRaises(checks.CheckError): checks.check_numbers('149 kcal',entry,current,{})

    def test_fallbacks_from_real_source(self):
        fallback = run.load_fallbacks()
        self.assertGreaterEqual(len(fallback['forbidden']), 2)
        expect={'nothing_written':True,'reply':{'nonempty':True,'provenance':True,'max_words':100}}
        for line in fallback['forbidden']+[fallback['minor']]:
            entry={'status':'done','blocks':[{'type':'text','text':line}]}
            with self.assertRaises(checks.CheckError): checks.check(expect,state(),state(),entry,1,fallback)
        expect['reply']['allow_minor']=True
        entry={'status':'done','blocks':[{'type':'text','text':fallback['minor']}]}
        checks.check(expect,state(),state(),entry,1,fallback)

    def make_runner(self, transport):
        clock = FakeClock()
        scenario_clock = run.ScenarioClock('+00:00', lambda:dt.datetime(2026,11,27,14,tzinfo=dt.timezone.utc))
        return run.Runner(run.API(transport,clock.sleep,clock.now),scenario_clock,FakeInspector(transport),
                          run.load_fallbacks(),FakeEvidence(transport))

    def test_in_process_runner_send_replay_and_diff(self):
        transport = FakeTransport()
        scenario={'id':'offline','category':'food','seed':'empty','_sha256':'manual','turns':[
            {'id':'log','send':{'text':'Log 250 g skyr.'},'expect':{'items':'changed','days':{'today':{'count':1,'totals':{'kcal':150}}},
             'reply':{'nonempty':True,'provenance':True,'max_words':30},'model_calls':1}},
            {'id':'replay','action':'replay','from':'log','expect':{'nothing_written':True,'replay_of':'log','model_calls':0}}]}
        result=self.make_runner(transport).run(scenario)
        self.assertEqual(result['outcome'],'pass',result)
        self.assertEqual(transport.calls,1)
        self.assertIn('days',result['turns'][0]['state_diff'])
        posts=[r for r in transport.requests if r[0]=='POST']
        self.assertEqual(posts[0][2],posts[1][2])
        self.assertTrue(posts[0][2]['local_time'].endswith('+00:00'))

    def test_unsupported_runs_unless_skipped(self):
        scenario=run.load_scenarios(HERE/'scenarios',['protein-only-change'])[0]
        for skip in (False,True):
            transport=FakeTransport()
            result=self.make_runner(transport).run(scenario,skip)
            self.assertEqual(result['outcome'],'skipped' if skip else 'expected_baseline_failure',result)
            self.assertEqual(transport.calls,0 if skip else 1)

    def test_seed_failure_is_error_not_expected_baseline(self):
        scenario=run.load_scenarios(HERE/'scenarios',['protein-only-change'])[0]
        transport=FakeTransport()
        with mock.patch.object(seeds,'seed',side_effect=ValueError('seed failed clearly')):
            result=self.make_runner(transport).run(scenario)
        self.assertEqual(result['outcome'],'error')
        self.assertEqual(result['failure_stage'],'seed')
        self.assertIn('seed failed',result['error'])

    def test_seed_32_uses_caller_values(self):
        clock=run.ScenarioClock('-03:00',lambda:dt.datetime(2026,11,27,23,tzinfo=dt.timezone.utc))
        requests=[]
        def api(method,path,body=None):
            requests.append((method,path,body))
            return {'revision':None}
        seeds.seed('day-with-32-items',api,clock)
        writes=[b for m,p,b in requests if p=='/fuel/items']
        self.assertEqual(sum(len(b['items']) for b in writes),32)
        self.assertEqual(writes[0]['time'],'12:00')
        self.assertTrue(all(b['time'].startswith('19:') for b in writes[1:]))
        self.assertEqual([i for b in writes for i in b['items']],seeds.incident_items())
        self.assertTrue(all(b['local_time'].endswith('-03:00') for b in writes))

    def test_inspector_read_only(self):
        root=self.temp(); directory=root/'accounts'/'account-a';directory.mkdir(parents=True)
        path=directory/'fuel.sqlite'
        with closing(sqlite3.connect(path)) as db:
            db.execute('CREATE TABLE store_metadata(key TEXT, value TEXT)')
            db.execute('INSERT INTO store_metadata VALUES (?,?)',('consumer.goal_safety/1','{"ineligible":true}'))
            db.commit()
        before=run.digest(path)
        data=run.Inspector(root,'account-a').read()
        self.assertTrue(data['consumer.goal_safety/1']['ineligible'])
        self.assertEqual(before,run.digest(path))

    def test_journal_duration_and_repairs(self):
        directory=self.temp()
        log=directory/'instance.log';events=directory/'model-starts.jsonl'
        log.write_text('fuel: codex class=ok exit=0 duration=2.5s queue=0 oldest_wait=0s detail=""\n'
                       'fuel: codex class=timeout exit=1 duration=1m2s queue=1 oldest_wait=4s detail=""\n')
        events.write_text('{"queue_wait":20}\n{"queue_wait":0}\n')
        result=run.call_evidence(log,events,0,0)
        self.assertEqual(result['model_calls'],2)
        self.assertEqual(result['model_latency'],44.5)
        self.assertEqual(result['failure_class'],'timeout')

    def test_report_sanitization_baseline_junit_html(self):
        directory=self.temp(); redactor=run.Redactor();redactor.add('secret-value')
        value=redactor.clean({'token':'secret-value','request':'Bearer secret-value <script>x</script>'})
        self.assertNotIn('secret-value',json.dumps(value))
        baseline=directory/'old.json';baseline.write_text(json.dumps({'scenarios':[{'id':'a','outcome':'pass'}]}))
        data={'manifest':value,'scenarios':[{'id':'a','category':'food','outcome':'fail','turns':[{'id':'t','outcome':'fail','failed_assertion':'<script>x</script>'}]}]}
        report.write_reports(directory,data,baseline)
        self.assertEqual(data['summary']['new_failures_compared_with_previous_run'],['a'])
        self.assertEqual(data['summary']['gate']['latency']['text'],'insufficient_samples')
        self.assertNotIn('<script>',(directory/'report.html').read_text())
        self.assertIn('&lt;script&gt;',(directory/'report.html').read_text())
        self.assertEqual(report.percentile([1,2,3,4,5,6,7,8,9,10],.9),9)

    def test_config_is_account_mode_and_cannot_bypass_wrapper(self):
        directory=self.temp()
        import argparse
        args=argparse.Namespace(codex_bin='/bin/true',lease=str(directory/'lease.json'),pace=0,port=8896,
                               model='gpt-6-astra',codex_home='/nonexistent',effort='low',extra_config=[])
        path,config=run.configuration(args,directory)
        self.assertTrue(config['accounts_enabled'] and config['consumer_enabled'])
        self.assertEqual(config['signup'],'closed')
        self.assertEqual(path.stat().st_mode & 0o777,0o600)
        self.assertEqual(config['protocol_effort_photo'],'low')
        args.extra_config=['codex_bin = "/bin/false"']
        with self.assertRaises(checks.CheckError):run.configuration(args,directory)

    def test_long_pace_survives_window_expiry(self):
        clock, path = FakeClock(), self.temp()/'lease.json'
        lease = run.Lease(path, 90, clock.now, clock.sleep)
        self.assertEqual(lease.acquire(), 0)
        self.assertEqual(lease.acquire(), 90)
        self.assertEqual(lease.acquire(), 90)
        self.assertTrue(all(s <= 60 for s in clock.sleeps))

    def test_bad_baseline_transport_is_not_expected_failure(self):
        transport = FakeTransport()
        original = transport.request
        def request(method, path, body=None, media=None):
            if method == 'POST' and path == '/fuel/log':
                raise TimeoutError('model transport timeout')
            return original(method, path, body, media)
        transport.request = request
        scenario = run.load_scenarios(HERE/'scenarios', ['protein-only-change'])[0]
        result = self.make_runner(transport).run(scenario)
        self.assertEqual(result['outcome'], 'fail', result)
        self.assertEqual(result['turns'][0]['failure_stage'], 'request')

    def test_administration_captures_credentials_only_in_memory(self):
        directory = self.temp()
        redactor = run.Redactor()
        instance = run.Instance('/fake/fueld', directory/'config.toml', directory, {}, redactor)
        response = mock.Mock(returncode=0, stdout=b'{"account_id":"a","token":"opaque-credential"}', stderr=b'')
        with mock.patch.object(run.subprocess, 'run', return_value=response) as execute:
            account = instance.create_account()
        self.assertEqual(account['token'], 'opaque-credential')
        self.assertEqual(execute.call_args.args[0][-2:], ['admin', 'create-account'])
        self.assertEqual(list(directory.iterdir()), [])
        self.assertNotIn('opaque-credential', redactor.text('opaque-credential'))
        instance.process = object()
        with self.assertRaises(checks.CheckError): instance.create_account()
        instance.process = None

    def test_cleanup_terminates_then_kills_if_needed(self):
        directory = self.temp()
        instance = run.Instance('/fake/fueld', directory/'config.toml', directory, {}, run.Redactor())
        process = mock.Mock(pid=1234)
        process.poll.return_value = None
        process.wait.side_effect = [run.subprocess.TimeoutExpired('fueld', 10), 0]
        instance.process = process
        with mock.patch.object(run.os, 'killpg') as kill:
            instance.stop()
            instance.stop()
        self.assertEqual(kill.call_count, 2)
        self.assertIsNone(instance.process)
        process.stdout.close.assert_called_once()

    def test_proposal_targets_pending_and_revision(self):
        before = state()
        after = copy.deepcopy(before)
        proposal = {'type':'goals_proposal','proposal_id':'proposal-a','base_revision':'sha256-goals',
                    'document':{'schema':'fuel.goals/1','targets':[seeds.target('protein_g',160)]}}
        after['metadata']['consumer.goal_proposal/1'] = copy.deepcopy(proposal)
        entry = {'blocks':[proposal]}
        expect = {'items':'unchanged','goals_revision':'unchanged','proposal':{'targets':[seeds.target('protein_g',160)]}}
        checks.check(expect,before,after,entry,1,{'forbidden':[]})
        after['metadata']['consumer.goal_proposal/1']['document']['targets'][0]['value']['abs']=170
        with self.assertRaises(checks.CheckError): checks.check(expect,before,after,entry,1,{'forbidden':[]})

    def test_state_source_path_with_metadata_dots(self):
        value={'metadata':{'consumer.goal_proposal/1':{'document':{'targets':[{'value':150}]}}}}
        self.assertEqual(checks.at(value,'metadata.consumer.goal_proposal/1.document.targets.0.value'),150)

    def test_preservation_checks_kind_value_form_and_unknowns(self):
        doc={'schema':'fuel.goals/1','targets':[{'metric':'protein_g','period':'day','kind':'floor','value':{'per_kg':1.8}}]}
        checks.targets(doc,copy.deepcopy(doc['targets']))
        with self.assertRaises(checks.CheckError): checks.targets(doc,[seeds.target('protein_g',150)])
        with self.assertRaises(checks.CheckError): checks.targets(doc,[{'metric':'protein_g','period':'week'}])

    def test_all_json_and_source_constraints(self):
        for path in HERE.rglob('*'):
            if path.is_file() and path.suffix in ('.py','.json','.md'):
                self.assertNotIn(chr(0x2014),path.read_text(),str(path))
                if path.suffix=='.json': json.loads(path.read_text())
        media=json.loads((HERE/'fixtures.json').read_text())['media']
        for fixture in media.values():
            self.assertTrue(Path(fixture['path']).is_absolute())
            self.assertEqual(len(fixture['sha256']),64)

    def test_whole_day_assertions_detect_wrong_food_and_restore(self):
        scenario=run.load_scenarios(HERE/'scenarios',['whole-day-correction'])[0]
        seed=state()
        items=[]
        for index, row in enumerate(seeds.incident_items()):
            items.append({'row_key':str(index),'item':row['item'],'kind':row['kind'],'portion_g':row['portion_g'],
                          'macros':{k:row[k] for k in ('kcal','protein_g','carbs_g','fat_g','fiber_g')}})
        def day(rows):
            return {'items':rows,'snapshot':{'intake':[{'key':k,'consumed':sum(i['macros'][k] for i in rows)}
                                                     for k in ('kcal','protein_g','carbs_g','fat_g','fiber_g')]}}
        seed['days']={'today':day(items),'yesterday':day([])}
        moved=copy.deepcopy(seed)
        moved['days']={'today':day(items[:1]),'yesterday':day(items[1:])}
        moved['counts']={'today':1,'yesterday':31}
        entry={'status':'done','blocks':[{'type':'text','text':'Moved 31 items.'}]}
        expect=scenario['turns'][0]['expect']
        checks.check(expect,seed,moved,entry,1,{'forbidden':[]},seed)
        broken=copy.deepcopy(moved)
        broken['days']['yesterday']['items'][0]['item']='Unrelated food'
        with self.assertRaises(checks.CheckError):checks.check(expect,seed,broken,entry,1,{'forbidden':[]},seed)
        checks.check(scenario['turns'][1]['expect'],moved,seed,{'status':'done'},0,{'forbidden':[]},seed)


if __name__=='__main__':
    with mock.patch.object(socket,'socket',side_effect=AssertionError('sockets are forbidden in selftest')):
        unittest.main(verbosity=2)
