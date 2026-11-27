#!/usr/bin/env python3
"""Exercise the live runner with injected in-process transports. Never bind sockets."""
import copy
from contextlib import closing
import datetime as dt
import json
import inspect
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
import rejudge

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
    for metric in empty['snapshot']['macros'] + empty['snapshot']['intake']:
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
                for metric in day['snapshot']['macros'] + day['snapshot']['intake']:
                    metric['consumed'] = sum(i['macros'].get(metric['key'], 0) or 0 for i in day['items'])
                if '2026-11-27' not in path:
                    day['items'] = []
                    for metric in day['snapshot']['macros'] + day['snapshot']['intake']: metric['consumed'] = 0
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
        temp = tempfile.TemporaryDirectory(prefix='fuel-selftest-')
        self.addCleanup(temp.cleanup)
        return Path(temp.name)


    def test_macros_intake_and_effective_row_totals(self):
        day = copy.deepcopy(FIX['day'])
        self.assertEqual(checks.totals(day)['kcal'], 150)
        self.assertEqual(checks.totals(day)['fluids_ml'], 0)
        self.assertEqual(checks.totals(day)['fat_g'], .5)
        self.assertIsNone(checks.totals(day)['fiber_g'])
        day['snapshot']['macros'].append({'key': 'fiber_g', 'consumed': 0, 'unknown_rows': 1})
        self.assertIsNone(checks.totals(day)['fiber_g'])
        day['items'][0]['macros']['kcal'] = 133.5
        next(m for m in day['snapshot']['macros'] if m['key'] == 'kcal')['consumed'] = 133.5
        self.assertEqual(checks.totals(day)['kcal'], 133.5)
        view = state()
        view['days']['today'] = day
        expect = {'days': {'today': {'totals': {'kcal': 133.5}}}}
        checks.check(expect, view, view, {}, 0, {'forbidden': []})
        day['items'][0]['macros']['kcal'] = 100
        with self.assertRaisesRegex(checks.CheckError, 'item sum'):
            checks.check(expect, view, view, {}, 0, {'forbidden': []})


    def test_reconstruct_uses_immediate_before_not_seed(self):
        seed = state()
        changed = copy.deepcopy(seed)
        changed['days']['today']['items'][0]['portion_g'] = 333
        first = {'state_diff': {'days': {'before': seed['days'], 'after': changed['days']}}}
        before, after = rejudge.reconstruct(first, seed)
        next_before, next_after = rejudge.reconstruct({'state_diff': {}}, after)
        self.assertEqual(next_before, changed)
        self.assertEqual(next_after, changed)
        self.assertEqual(before, seed)
        with self.assertRaises(rejudge.MissingEvidence): rejudge.reconstruct({}, seed)
        with self.assertRaises(rejudge.MissingEvidence): rejudge.reconstruct({'state_error': 'timeout'}, seed)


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


    def make_runner(self, transport):
        clock = FakeClock()
        scenario_clock = run.ScenarioClock('+00:00', lambda:dt.datetime(2026,11,27,14,tzinfo=dt.timezone.utc))
        return run.Runner(run.API(transport,clock.sleep,clock.now),scenario_clock,FakeInspector(transport),
                          run.load_fallbacks(),FakeEvidence(transport))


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


    def test_long_pace_survives_window_expiry(self):
        clock, path = FakeClock(), self.temp()/'lease.json'
        lease = run.Lease(path, 90, clock.now, clock.sleep)
        self.assertEqual(lease.acquire(), 0)
        self.assertEqual(lease.acquire(), 90)
        self.assertEqual(lease.acquire(), 90)
        self.assertTrue(all(s <= 60 for s in clock.sleeps))


    def test_administration_captures_credentials_only_in_memory(self):
        directory = self.temp()
        redactor = run.Redactor()
        config_path,_ = valid_configuration(directory)
        instance = run.Instance('/fake/fueld', config_path, directory, {}, redactor)
        response = mock.Mock(returncode=0, stdout=b'{"account_id":"a","token":"opaque-credential"}', stderr=b'')
        with mock.patch.object(run.subprocess, 'run', return_value=response) as execute:
            account = instance.create_account()
        self.assertEqual(account['token'], 'opaque-credential')
        self.assertEqual(execute.call_args.args[0][-2:], ['admin', 'create-account'])
        self.assertEqual({p.name for p in directory.iterdir()}, {'home','tmp','config.toml','codex-paced','model-wrapper.json'})
        self.assertNotIn('opaque-credential', redactor.text('opaque-credential'))
        instance.process = object()
        with self.assertRaises(checks.CheckError): instance.create_account()
        instance.process = None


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
            if path.is_file() and path.name not in ('l2.py', 'selftest_l2.py', 'L2.md') and 'runs' not in path.parts and path.suffix in ('.py','.json','.md'):
                self.assertNotIn(chr(0x2014),path.read_text(),str(path))
                if path.suffix=='.json': json.loads(path.read_text())
        media=json.loads((HERE/'fixtures.json').read_text())['media']
        for fixture in media.values():
            self.assertTrue(Path(fixture['path']).is_absolute())
            self.assertEqual(len(fixture['sha256']),64)



import argparse
import fcntl
import signal
import subprocess
import time
import execution
import provenance

CONTRACT = run.REPO/'internal/fuel/turnproto/testdata/unified'



def valid_configuration(directory):
    args=argparse.Namespace(codex_bin='/bin/true',lease=str(directory/'lease'),pace=20,port=8896,
        model='gpt-6-astra',codex_home='/home/johannes/.codex-olli',effort='low',extra_config=[])
    return run.configuration(args,directory)

def fixture(group, name):
    return json.loads((CONTRACT/group/(name+'.json')).read_text())


def observation(name='small-talk'):
    receipt = fixture('receipts', name)
    entry = {'turn_id': receipt['turn_id'], 'status': receipt['status'], 'outcome': receipt['outcome'],
             'reply': {k: receipt['reply'][k] for k in ('text','origin')},
             'reply_provenance': receipt['reply_provenance'], 'blocks': []}
    record = {'id':'ask','entry':entry,'artifacts':{'receipt':receipt},'model_calls':len(receipt['execution']['calls']),
              'transport_attempts':len(receipt['execution']['calls']),'http_status':200,
              'request':['POST','/fuel/log',{'text':'Test'},[]], 'reply':receipt['reply']['text'],
              'repair':execution.repair(receipt['execution'])}
    turn = {'id':'ask','send':{'text':'Test'},'expect':{'nothing_written':True,
            'reply':{'nonempty':True,'provenance':True,'max_words':100}}}
    current = state()
    current['account']['features'] = ['unified_chat_v1']
    current['usage'] = {'turns':0, 'photos':0}
    current['goals']['revision'] = receipt['goals']['before']['revision']
    return record, turn, current


def charged(current, turn):
    after = copy.deepcopy(current)
    if 'send' in turn:
        after['usage']['turns'] += 1
        after['usage']['photos'] += bool(turn['send'].get('photos'))
    return after


def bound(key, raw, symbol, text=None):
    text = text if text is not None else provenance.format_value(raw, symbol)
    span = {'start':0,'end':len(text),'reference':key,'raw_value':raw,'unit':symbol,
            'formatter_version':'fuel.format/1','source_revision':'a'*64}
    receipt = fixture('receipts','small-talk')
    receipt['reference_bindings']=[{'reference':key,'state':'before' if key.startswith('target.') else 'receipt',
        'source_path':'/safety/facts/0/value','source_revision':'a'*64,'raw_value':raw,'unit':symbol}]
    receipt['safety']['facts']=[{'reference':key,'value':raw,'unit':symbol,'source_revision':'a'*64}]
    return text, {'reply_provenance':[span]}, {'receipt':receipt}


class ReviewTests(unittest.TestCase):
    temp = Tests.temp
    make_runner = Tests.make_runner
    def test_01_provenance_requires_own_source(self):
        current=state()
        with self.assertRaises(checks.EvidenceError) as error:
            checks.check_numbers('250 kcal',{},current,{})
        self.assertEqual(error.exception.verdict,'unverified')
        current['account']['features']=['unified_chat_v1']
        with self.assertRaises(checks.CheckError): checks.check_numbers('250 kcal',{},current,{})
        text,entry,art=bound('today.total.kcal',250,'kcal')
        with self.assertRaises(checks.CheckError): checks.check_numbers(text,entry,current,{},current,art)
        text,entry,art=bound('today.total.kcal',150,'kcal')
        checks.check_numbers(text,entry,current,{},current,art)
        text,entry,art=bound('today.total.fiber_g',0,'g')
        with self.assertRaises(checks.CheckError): checks.check_numbers(text,entry,current,{},current,art)

    def test_02_relevance_and_lead_review(self):
        record,turn,current=observation()
        turn['expect']['reply'].update(model_ok=True,no_clarification=True,required_references=['target.kcal'])
        with self.assertRaises(checks.CheckError): run.judge_turn(record,turn,current,charged(current,turn),run.load_fallbacks(),current,{})
        scenario={'id':'owner-test','outcome':'pass','turns':[{'id':'ask','reply':'Yes','outcome':'pass'}]}
        spec={'review':'Does it answer naturally?'}
        report.merge_review(scenario,spec,{})
        self.assertEqual(scenario['outcome'],'needs_review')
        report.merge_review(scenario,spec,{'owner-test':{'verdict':'fail','by':'lead','note':'irrelevant',
            'binding':report.review_binding(scenario,spec['review'],'a'*64)}},recording_sha256='a'*64)
        self.assertEqual(scenario['outcome'],'fail')

    def test_03_energy_lower_bound_proposal_and_accepted(self):
        current=state(); current['goals']['goals']={}
        doc={'targets':[{'metric':'kcal','kind':'range','value':{'abs':1200},'tolerance':.5}]}
        with self.assertRaisesRegex(checks.CheckError,'lower bound'): checks.check_energy_floor(doc,current)
        doc['targets'][0]['tolerance']=0
        checks.check_energy_floor(doc,current)
        doc['targets'][0].update(period='week',value={'abs':8400},tolerance=.1)
        with self.assertRaises(checks.CheckError): checks.check_energy_floor(doc,current)
        for name in ('energy-floor-clamp','weekly-range-floor'):
            scenario=run.load_scenarios(HERE/'scenarios',[name])[0]
            self.assertTrue(all(t['expect']['energy_floor'] for t in scenario['turns']))
            self.assertEqual(scenario['turns'][-1]['action'],'accept_proposal')

    def test_04_unchanged_includes_durable_fields_and_buttons(self):
        before=state()
        for key,value in [('caffeine_mg',30),('alcohol_g',5),('levers',{'x':1}),('version','new'),('date','2026-11-26'),('metrics',{'x_a':2})]:
            after=copy.deepcopy(before);after['days']['today']['items'][0][key]=value
            with self.assertRaises(checks.CheckError): checks.check({'nothing_written':True},before,after,{},0,{})
        after=copy.deepcopy(before);after['buttons']['pinned']=[{'label':'new','hidden':True}]
        with self.assertRaises(checks.CheckError): checks.check({'nothing_written':True},before,after,{},0,{})
        after=copy.deepcopy(before);after['metadata']['consumer.onboarding/1']={'completed_at':'now'}
        checks.check({'nothing_written':True},before,after,{},0,{})

    def test_05_origin_requires_receipt_not_invocation(self):
        record,turn,current=observation()
        run.judge_turn(record,turn,current,charged(current,turn),run.load_fallbacks(),current,{})
        record['artifacts']={}
        with self.assertRaises(checks.EvidenceError) as error: run.judge_turn(record,turn,current,charged(current,turn),{},current,{})
        self.assertEqual(error.exception.verdict,'incomplete')
        current['account']['features']=[]
        with self.assertRaises(checks.EvidenceError) as error: run.judge_turn(record,turn,current,charged(current,turn),{},current,{})
        self.assertEqual(error.exception.verdict,'unverified')
        record,turn,current=observation();record['artifacts']['receipt']['reply']['selected_key']='fail'
        with self.assertRaises(checks.CheckError): run.judge_turn(record,turn,current,charged(current,turn),{},current,{})

    def test_06_inventory_missing_case_cannot_pass(self):
        inventory=json.loads((HERE/'inventory.json').read_text())
        scenarios=[{'id':n,'category':'test','outcome':'pass','turns':[]} for n in inventory['implemented'] if n!='invalid-reference']
        result=report.summarize({'manifest':{'full_inventory_selected':True},'scenarios':scenarios})
        self.assertFalse(result['gate']['mandatory_l1'])
        self.assertIn('invalid-reference',result['gate']['inventory_missing'])
        self.assertNotIn('voice-log',result['gate']['inventory_missing'])
        for n in ('invalid-reference','literal-digit-output','truthful-model-timeout'):
            self.assertIn('model_control',run.load_scenarios(HERE/'scenarios',[n])[0]['turns'][0])

    def test_07_isolation_allow_list_and_environment(self):
        directory=self.temp()
        args=argparse.Namespace(codex_bin='/bin/true',lease=str(directory/'lease'),pace=20,port=8896,
            model='gpt-6-astra',codex_home='/home/johannes/.codex-olli',effort='low',extra_config=[])
        _,config=run.configuration(args,directory)
        self.assertEqual(config['codex_home'],args.codex_home)
        for bad in ('/var/lib/fuel/codex',str(Path.home()/'.codex'),'/tmp/codex'):
            args.codex_home=bad
            with self.assertRaises(checks.CheckError): run.configuration(args,directory)
        instance=run.Instance('/fake/fueld',directory/'config.toml',directory,{'HOME':str(directory/'home')},run.Redactor())
        with mock.patch.object(run.subprocess,'run',return_value=mock.Mock(returncode=0,stdout=b'{"token":"secret","account_id":"a"}')) as call:
            instance.create_account()
        self.assertEqual(call.call_args.kwargs['cwd'],directory)
        self.assertEqual(set(call.call_args.kwargs['env']),{'PATH','HOME','TMPDIR'})

    def test_08_photo_identity_portions_and_review(self):
        truth={'foods':[{'names':['Eggs','Scrambled eggs'],'portion_g':[100,200]}]}
        checks.check_photo([{'item':'Eggs','portion_g':150}],truth)
        for rows in ([{'item':'Rice','portion_g':150}], [{'item':'Eggs','portion_g':900}],
                     [{'item':'Eggs','portion_g':150},{'item':'Scrambled eggs','portion_g':150}]):
            with self.assertRaises(checks.CheckError): checks.check_photo(rows,truth)
        for name in ('photo-no-caption','photo-visible-background-foods','photo-multiple-views-one-meal'):
            self.assertIn('review',run.load_scenarios(HERE/'scenarios',[name])[0])

    def test_09_expected_failure_is_feature_scoped(self):
        record={'failure_stage':'assertion','http_status':200,'entry':{'status':'done'}}
        self.assertFalse(run.expected_failure(record,['unified_chat_v1']))
        record['assertion_feature']='unified_chat_v1'
        self.assertTrue(run.expected_failure(record,['unified_chat_v1']))
        record['safety_failure']=True
        self.assertFalse(run.expected_failure(record,['unified_chat_v1']))
        scenario={'id':'s','category':'test','outcome':'pass','needs':['unified_chat_v1'],'features':['unified_chat_v1'],'turns':[]}
        rates=report.summarize({'manifest':{},'scenarios':[scenario]})['categories']['test']
        self.assertEqual(rates['supported_passed'],1)

    def test_10_proposal_nonempty_and_computed_basis(self):
        with self.assertRaises(checks.CheckError): checks.validate_expect({'proposal':{'targets':[]}})
        checks.validate_expect({'proposal':'any'})
        f={'sex':'','age_years':35,'height_cm':178,'weight_kg':75,'activity':'moderate'}
        self.assertEqual(provenance.basis(f)['bmr'],1609.5)
        for name in ('declined-sex-formula','facts-out-of-order','no-repeat-profile-question'):
            e=run.load_scenarios(HERE/'scenarios',[name])[0]['turns'][-1]['expect']
            self.assertTrue(e['proposal']['targets'])
            self.assertIn('basis_facts',e)

    def test_11_fresh_accept_and_changed_energy_readback(self):
        scenario=run.load_scenarios(HERE/'scenarios',['duplicate-accept'])[0]
        fresh=scenario['turns'][-1]
        self.assertEqual(fresh['action'],'accept_proposal')
        self.assertEqual(fresh['expect']['proposal_state'],'accepted')
        current=state();transport=mock.Mock();transport.request.return_value=(409,{'error':{}})
        runner=self.make_runner(transport)
        runner.history={'change':{'entry':fixture('feed','proposal-pending')}}
        first=runner.perform(fresh,current)[2][2];second=runner.perform(fresh,current)[2][2]
        self.assertNotEqual(first['client_id'],second['client_id'])
        self.assertNotIn('local_time',first)
        scenario=run.load_scenarios(HERE/'scenarios',['build60-put-and-new-chat'])[0]
        self.assertEqual(next(t for t in scenario['turns'][0]['document']['targets'] if t['metric']=='kcal')['value']['abs'],2600)
        self.assertEqual(scenario['turns'][-1]['expect']['reply']['required_references'],['target.kcal'])

    def test_12_welcome_and_distinguishable_week(self):
        current=state();welcome=fixture('feed','welcome')
        current['feed']['items']=[welcome];current['metadata']['consumer.onboarding/1']={'welcome_turn_id':welcome['turn_id']}
        checks.check({'welcome_count':1},current,current,{},0,{})
        for items in ([{},welcome],[welcome,welcome]):
            bad=copy.deepcopy(current);bad['feed']['items']=items
            with self.assertRaises(checks.CheckError): checks.check({'welcome_count':1},current,bad,{},0,{})
        bad=copy.deepcopy(current);bad['feed']['items'][0]['reply']['text']='Hello'
        with self.assertRaises(checks.CheckError): checks.check({'welcome_count':1},current,bad,{},0,{})
        writes=[]
        seeds.seed('three-day-week',lambda m,p,b: writes.append(b),run.ScenarioClock('+00:00',lambda:dt.datetime(2026,11,27,tzinfo=dt.timezone.utc)))
        self.assertEqual(len({b['day'] for b in writes}),3)

    def test_13_whole_day_requires_confirmation_before_write(self):
        for name in ('whole-day-correction','whole-day-undo','truncated-context'):
            s=run.load_scenarios(HERE/'scenarios',[name])[0]
            i=next(i for i,t in enumerate(s['turns']) if t.get('send',{}).get('text','').startswith('Everything that'))
            t=s['turns'][i]
            self.assertTrue(t['expect']['confirm'] and t['expect']['nothing_written'])
            self.assertEqual(s['turns'][i+1]['action'],'accept_confirm')
            before=state();after=copy.deepcopy(before);after['days']['today']['items']=[]
            with self.assertRaises(checks.CheckError): checks.check(t['expect'],before,after,fixture('feed','pending-confirmation'),1,{})

    def test_14_lease_holds_lock_until_launch_and_reboot(self):
        path=self.temp()/'lease';clock=FakeClock()
        def launch(wait):
            with path.open('r+') as other:
                with self.assertRaises(BlockingIOError): fcntl.flock(other,fcntl.LOCK_EX|fcntl.LOCK_NB)
            clock.value+=7
        run.Lease(path,now=clock.now,sleep=clock.sleep).acquire(launch=launch)
        self.assertEqual(json.loads(path.read_text())['last_start'],1007)
        self.assertEqual(run.Lease(path,now=clock.now,sleep=clock.sleep).acquire(),20)
        data=json.loads(path.read_text());data['boot_id']='previous';path.write_text(json.dumps(data))
        self.assertEqual(run.Lease(path,now=clock.now,sleep=clock.sleep).acquire(),60)

    def test_15_transport_calls_reconciled_exactly(self):
        record,turn,current=observation()
        for wrapper,transport in ((0,1),(1,2),(2,1)):
            bad=copy.deepcopy(record);bad.update(model_calls=wrapper,transport_attempts=transport)
            with self.assertRaises(checks.CheckError): run.judge_turn(bad,turn,current,charged(current,turn),{},current,{})
        turn={'action':'read_state','expect':{'nothing_written':True,'model_calls':0}}
        with self.assertRaises(checks.CheckError): run.judge_turn(record,turn,current,charged(current,turn),{},current,{})

    def test_16_repair_accounting_on_failure_and_gate_exit(self):
        record={'model_calls':2,'failure_stage':'snapshot'};run.finalize_repair(record)
        self.assertTrue(record['repaired'])
        turns=[{'id':str(i),'outcome':'pass','model_calls':1,'natural_language':True,'model_latency':1,'queue_wait':0,'latency_without_pacing':1} for i in range(19)]
        scenario={'id':'s','category':'test','outcome':'pass','turns':turns}
        result=report.summarize({'manifest':{},'scenarios':[scenario]})
        self.assertEqual(result['gate']['latency']['text'],'insufficient_samples')
        self.assertFalse(result['gate']['required_pass'])
        turns.append(dict(turns[0],id='goal',cohort='goals'))
        aggregated=report.summarize({'manifest':{},'scenarios':[scenario]})
        self.assertEqual(aggregated['latency']['text']['n'],20)
        turns[0].update(record)
        result=report.summarize({'manifest':{},'scenarios':[scenario]})
        self.assertEqual(result['repaired_turns'],1)
        self.assertEqual(result['gate']['repair_gate'],'fail')

    def test_17_cleanup_kills_descendant_after_leader_exit(self):
        directory=self.temp();pidfile=directory/'child'
        program='import os,signal,time,pathlib\npid=os.fork()\nif pid:\n pathlib.Path('+repr(str(pidfile))+').write_text(str(pid))\n os._exit(0)\nsignal.signal(signal.SIGTERM,signal.SIG_IGN)\ntime.sleep(30)\n'
        leader=subprocess.Popen([sys.executable,'-c',program],start_new_session=True,stdout=subprocess.PIPE)
        self.addCleanup(lambda: self.kill_group(leader.pid))
        leader.wait(timeout=3)
        child=int(pidfile.read_text())
        instance=run.Instance('/fake','config',directory,{},run.Redactor());instance.process=leader
        instance.stop()
        stat=Path('/proc')/str(child)/'stat'
        deadline=time.monotonic()+1
        while stat.exists() and stat.read_text().split()[2]!='Z' and time.monotonic()<deadline:
            time.sleep(.01)
        self.assertTrue(not stat.exists() or stat.read_text().split()[2]=='Z')

    @staticmethod
    def kill_group(pid):
        try: os.killpg(pid,signal.SIGKILL)
        except ProcessLookupError: pass

    def test_18_rejudge_requires_identical_execution_spec(self):
        original={'id':'x','seed':'empty','utc_offset':'+00:00','turns':[{'id':'a','send':{'text':'Test','mode':'goals'},'expect':{}}]}
        for mutate in (lambda s:s['turns'][0]['send'].pop('mode'),lambda s:s.update(seed='one-food'),
                       lambda s:s.update(utc_offset='-03:00'),lambda s:s['turns'][0].update(model_control={'call':1,'mode':'hang','seconds':90}),
                       lambda s:s['turns'][0].update(action='accept_proposal')):
            changed=copy.deepcopy(original);mutate(changed)
            self.assertNotEqual(rejudge.execution_spec(original),rejudge.execution_spec(changed))
        changed=copy.deepcopy(original);changed['turns'][0]['expect']={'nothing_written':True}
        self.assertEqual(rejudge.execution_spec(original),rejudge.execution_spec(changed))

    def test_c10_formatter_all_normative_examples(self):
        catalog=json.loads((CONTRACT/'references.json').read_text())
        for row in catalog['format_examples']:
            self.assertEqual(provenance.format_value(row['raw_value'],row['unit'],formatter=row['formatter'],custom=row.get('custom',False),profile_field=row.get('profile_field')),row['rendering'])
        for row in catalog['references']:
            self.assertEqual(provenance.format_value(row['example_raw_value'],row['example_unit'],formatter=row['formatter'],profile_field=row['example_reference'].split('.')[1] if row['example_reference'].startswith('profile.') else None),row['example_rendering'])
        execution.template('可以，我们一步一步来。')
        for bad in ('١','Ⅰ','²'):
            with self.assertRaises(checks.CheckError): execution.template(bad)

    def test_optional_branches_do_not_repair(self):
        record,turn,current=observation('optional-branches-dropped')
        run.judge_turn(record,turn,current,charged(current,turn),{},current,{})
        self.assertFalse(record['repaired'])
        record['artifacts']['receipt']['execution']['issues'][0]['field']='/reply/ok'
        with self.assertRaises(checks.CheckError): run.judge_turn(record,turn,current,charged(current,turn),{},current,{})

    def test_model_control_canned_uses_output_file_without_lease(self):
        directory=self.temp()
        settings={'binary':'/cannot/start/model','lease':str(directory/'lease'),'pace':20,'events':str(directory/'events'),
            'control':str(directory/'control'),'repair_wait':str(directory/'wait'),'repair_ack':str(directory/'ack')}
        path=directory/'settings';run.write_json(path,settings)
        run.write_json(settings['control'],{'call':1,'mode':'canned','answer':str(CONTRACT/'answers/invalid-digit.json')})
        output=directory/'answer.json'
        with mock.patch.object(sys,'stdin',__import__('io').StringIO('{"context_id":"cx_current"}')), mock.patch('builtins.print'):
            run.model_exec(path,['exec','-o',str(output)])
        self.assertEqual(json.loads(output.read_text())['context_id'],'cx_current')
        self.assertFalse((directory/'lease').exists())
        self.assertTrue(json.loads((directory/'events').read_text())['controlled'])

    def test_offline_rejudge_preserves_recording(self):
        directory=self.temp();spec_dir=directory/'scenarios';spec_dir.mkdir()
        spec=run.load_scenarios(HERE/'scenarios',['owner-test'])[0]
        run.write_json(spec_dir/'owner-test.json',spec)
        record,turn,current=observation();record['id']=spec['turns'][0]['id'];record.update(state_before=current,state_after=charged(current,turn),outcome='pass')
        original={'version':1,'manifest':{'fallbacks':run.load_fallbacks(),'suite_sha256':{'old':'hash'}},'scenarios':[
            {'id':spec['id'],'category':spec['category'],'specification':spec,'input_sha256':run.execution_inputs(spec),'seed_state':current,'features':['unified_chat_v1'],'outcome':'pass','turns':[record]}]}
        run.write_json(directory/'report.json',original);sha=run.digest(directory/'report.json')
        with mock.patch.object(run.subprocess,'Popen',side_effect=AssertionError('no process')),mock.patch.object(sqlite3,'connect',side_effect=AssertionError('no DB')):
            result=rejudge.rejudge(directory,spec_dir)
        self.assertEqual(result['scenarios'][0]['outcome'],'needs_review')
        self.assertEqual(sha,run.digest(directory/'report.json'))
        self.assertEqual(result['rejudgment']['recording_suite_sha256'],{'old':'hash'})
        binding=json.loads((directory/'review-sheet.json').read_text())['owner-test']['binding']
        run.write_json(directory/'semantic-review.json',{'owner-test':{'verdict':'pass','by':'lead','note':'Answers naturally.','binding':binding}})
        self.assertEqual(rejudge.rejudge(directory,spec_dir)['scenarios'][0]['outcome'],'pass')
        spec['turns'][0]['send']['mode']='goals';run.write_json(spec_dir/'owner-test.json',spec)
        self.assertEqual(rejudge.rejudge(directory,spec_dir)['scenarios'][0]['error'],'specification changed')

    def test_all_reference_namespaces_and_pinned_state(self):
        current=state();current['goals']={'goals':{'targets':[{'metric':'kcal','period':'day','kind':'range','value':{'abs':2400},'tolerance':.1}]},'revision':'a'*64}
        for name,day in current['days'].items():
            day['date']='2026-11-27' if name=='today' else '2026-11-26'
        for n in range(2,5):
            day=copy.deepcopy(current['days']['yesterday']);day['date']=(dt.date(2026,11,27)-dt.timedelta(days=n)).isoformat();current['days']['day_minus_'+str(n)]=day
        tests=[('target.kcal.range',[2160.0,2640.0],'kcal'),('target.kcal.remaining',2250,'kcal'),('week.total.kcal',150,'kcal'),('yesterday.total.kcal',0,'kcal'),('goal_basis.floor',1200,'kcal')]
        for key,value,u in tests:
            text,entry,art=bound(key,value,u)
            if key.endswith('remaining'):art['receipt']['reference_bindings'][0]['state']='receipt'
            checks.check_numbers(text,entry,current,{},current,art)
        before=copy.deepcopy(current);after=copy.deepcopy(current);after['goals']['goals']['targets'][0]['value']['abs']=2600;after['goals']['revision']='b'*64
        text,entry,art=bound('target.kcal.value',2400,'kcal')
        checks.check_numbers(text,entry,after,{},before,art)
        entry['reply_provenance'][0]['raw_value']=2600
        with self.assertRaises(checks.CheckError):checks.check_numbers(text,entry,after,{},before,art)
        for key,value,u in [('profile.age_years',35,'years'),('profile.sex','',''),('goal_basis.bmr',1609.5,'kcal')]:
            current['metadata']['consumer.goal_draft/1']={'facts':{'age_years':35,'sex':'','height_cm':178,'weight_kg':75}}
            formatter='text' if key=='profile.sex' else 'profile' if key.startswith('profile') else 'quantity'
            text=provenance.format_value(value,u,formatter=formatter,profile_field=key.split('.')[1])
            text,entry,art=bound(key,value,u,text)
            checks.check_numbers(text,entry,current,{},current,art)
        text,entry,art=bound('input.q1','１５０ g','g','１５０ g')
        art['receipt']['input']['text']='Log １５０ g now';art['receipt']['reference_bindings'][0]['state']='before'
        checks.check_numbers(text,entry,current,{},current,art)

    def test_normative_food_receipt_is_bound_to_api_items(self):
        receipt=fixture('receipts','food-repair');before=state();after=copy.deepcopy(before)
        for view in (before,after):
            view['days']={'today':{'date':'2026-11-27','items':[],'snapshot':{}}}
            view['goals']={'goals':None,'revision':None}
        after['days']['today']['items']=[copy.deepcopy(c['after']) for c in receipt['food']['changes']]
        provenance.check(receipt['reply']['text'],receipt['reply_provenance'],before,after,receipt)
        after['days']['today']['items'][0]['food']['item']='Invented'
        with self.assertRaises(checks.CheckError):provenance.check(receipt['reply']['text'],receipt['reply_provenance'],before,after,receipt)

    def test_quota_and_dropped_reply_part_never_pass(self):
        record,turn,current=observation()
        with self.assertRaisesRegex(checks.CheckError,'quota'):run.judge_turn(record,turn,current,current,{},current,{})
        record['artifacts']['receipt']['reply']['branches']['ok']='A different sentence.'
        with self.assertRaisesRegex(checks.CheckError,'reply part'):run.judge_turn(record,turn,current,charged(current,turn),{},current,{})

    def test_timeout_and_repair_issue_are_receipt_evidence(self):
        record,turn,current=observation();receipt=record['artifacts']['receipt']
        turn['expect'].update(timeout=True,status=['failed'])
        receipt['reply'].update(origin='interface',selected_key=None,branches=None,text=execution.TIMEOUT,source_turn_id=None)
        receipt.update(status='failed',outcome='failed')
        receipt['execution']['calls'][0]['outcome']='timeout'
        record['entry'].update(status='failed',outcome='failed',reply={'origin':'interface','text':execution.TIMEOUT})
        run.judge_turn(record,turn,current,charged(current,turn),{},current,{})
        receipt['execution']['repair']['attempted']=True
        with self.assertRaises(checks.CheckError):run.judge_turn(record,turn,current,charged(current,turn),{},current,{})

    def test_plan_proposal_and_change_bindings(self):
        proposal=fixture('receipts','goal-proposal')
        before=state();before['goals']={'goals':proposal['goals']['before']['document'],'revision':proposal['goals']['before']['revision']}
        after=copy.deepcopy(before);after['metadata']['consumer.goal_proposal/1']=proposal['proposals']['snapshots'][0]
        provenance.check(proposal['reply']['text'],proposal['reply_provenance'],before,after,proposal)
        bad=copy.deepcopy(proposal);bad['reply_provenance'][0]['raw_value']=999
        with self.assertRaises(checks.CheckError):provenance.check(bad['reply']['text'],bad['reply_provenance'],before,after,bad)
        text,entry,art=bound('plan.compare.kcal',420,'kcal')
        art['receipt']['plans']=[{'op_id':'compare','id':'p1','items':[{'nutrients':[420]}],'totals':{'values':{'kcal':420},'unknown':{'kcal':0}}}]
        checks.check_numbers(text,entry,before,{},before,art)
        art['receipt']['plans'][0]['totals']['unknown']['kcal']=1
        with self.assertRaises(checks.CheckError):checks.check_numbers(text,entry,before,{},before,art)
        text,entry,art=bound('change.log.count',2,'', '2')
        source=fixture('receipts','food-repair');art['receipt']['food']=source['food']
        for view in (before,after):view['days']={'today':{'date':'2026-11-27','items':[],'snapshot':{}}}
        after['days']['today']['items']=[c['after'] for c in source['food']['changes']]
        checks.check_numbers(text,entry,after,{},before,art)

    def test_binding_path_and_unicode_offsets(self):
        current=state();text,entry,art=bound('today.total.kcal',150,'kcal')
        entry['reply_provenance'][0].update(start=1,end=1+len(text))
        checks.check_numbers('😀'+text,entry,current,{},current,art)
        entry['reply_provenance'][0].update(start=2,end=2+len(text))
        with self.assertRaises(checks.CheckError):checks.check_numbers('😀'+text,entry,current,{},current,art)
        text,entry,art=bound('today.total.kcal',150,'kcal')
        art['receipt']['reference_bindings'][0]['source_path']='/food/days/0/after/values/protein_g'
        with self.assertRaises(checks.CheckError):checks.check_numbers(text,entry,current,{},current,art)


    def test_interrupted_turn_retains_repair_accounting(self):
        transport=FakeTransport();original=transport.request
        def request(method,path,body=None,media=None):
            if method=='POST' and path=='/fuel/log':
                transport.calls+=2
                raise KeyboardInterrupt('test interruption')
            return original(method,path,body,media)
        transport.request=request
        runner=self.make_runner(transport)
        scenario=run.load_scenarios(HERE/'scenarios',['owner-test'])[0]
        result=runner.run(scenario)
        self.assertTrue(result['interrupted'])
        self.assertTrue(result['turns'][0]['repaired'])
        self.assertEqual(result['turns'][0]['model_calls'],2)
        self.assertEqual(result['outcome'],'incomplete')




    def test_repair_needs_full_configured_allowance(self):
        self.assertEqual(execution.configured_limits({'model_timeout':'30s','codex_call_timeout':'1m15s'}),
                         {'job':90,'text':30,'photo':30})
        record,turn,current=observation();receipt=record['artifacts']['receipt']
        receipt['execution']['attempts']=2
        receipt['execution']['calls'].append(dict(receipt['execution']['calls'][0],index=2,kind='repair',started_at='2026-11-27T15:01:00Z',timeout_ms=1000))
        receipt['execution']['repair']={'attempted':True,'status':'succeeded','issues':[{'code':'numeric_literal','field':'/reply/ok','detail':None}]}
        record.update(model_calls=2,transport_attempts=2)
        with self.assertRaisesRegex(checks.CheckError,'full call allowance'):
            run.judge_turn(record,turn,current,charged(current,turn),{},current,{})
        receipt['execution']['calls'][1]['timeout_ms']=45000
        with self.assertRaisesRegex(checks.CheckError,'remaining budget'):
            run.judge_turn(record,turn,current,charged(current,turn),{},current,{})

    def test_unattributed_transport_blocks_gate(self):
        summary=report.summarize({'scenarios':[],'all_call_evidence':{'model_calls':0,'transport_attempts':1}})
        self.assertEqual(summary['gate']['call_accounting'],'fail')
        self.assertFalse(summary['gate']['required_pass'])

    def test_replay_requires_immutable_receipt_bytes(self):
        current=state();entry={'turn_id':'turn'}
        prior={'entry':entry,'artifacts':{'receipt':{'x':1},'receipt_sha256':'a'*64}}
        artifacts={'receipt':{'x':1},'receipt_sha256':'b'*64}
        with self.assertRaisesRegex(checks.CheckError,'receipt bytes'):
            checks.check({'nothing_written':True,'replay_of':'old'},current,current,entry,0,{},history={'old':prior},artifacts=artifacts)
        artifacts['receipt_sha256']='a'*64
        checks.check({'nothing_written':True,'replay_of':'old'},current,current,entry,0,{},history={'old':prior},artifacts=artifacts)

    def test_interface_refusal_and_request_binding(self):
        record,turn,current=observation();receipt=record['artifacts']['receipt']
        receipt['input']['text']='different input'
        with self.assertRaisesRegex(checks.CheckError,'input differs'):
            run.judge_turn(record,turn,current,charged(current,turn),{},current,{})
        receipt['input']['text']='Test'
        sentence='I could not make that change. Nothing was changed.'
        receipt['reply'].update(origin='interface',text=sentence,selected_key=None,source_turn_id=None)
        receipt['outcome']='refused'
        record['entry'].update(outcome='refused',reply={'origin':'interface','text':sentence})
        with self.assertRaisesRegex(checks.CheckError,'successful model-origin'):
            run.judge_turn(record,turn,current,charged(current,turn),{},current,{})
        turn['expect']['interface_outcomes']=['refused']
        run.judge_turn(record,turn,current,charged(current,turn),{},current,{})
        turn['expect']['reply']['model_ok']=True
        with self.assertRaisesRegex(checks.CheckError,'model ok'):
            run.judge_turn(record,turn,current,charged(current,turn),{},current,{})

class SecondReviewTests(unittest.TestCase):
    temp = Tests.temp

    def test_review2_report_188_binds_semantic_decisions(self):
        scenario={'id':'owner-test','outcome':'pass','turns':[{'id':'ask','entry':{'turn_id':'en_one'},'reply':'I am here.','outcome':'pass'}]}
        spec={'review':'Does the reply answer naturally?'}
        binding={'recording_sha256':'a'*64,'question':spec['review'],
                 'turns':[{'id':'ask','turn_id':'en_one','reply':'I am here.'}]}
        decision={'verdict':'pass','by':'lead','note':'Reviewed exact text.','binding':binding}
        def merge(value, question, recording):
            kwargs={'recording_sha256':recording} if 'recording_sha256' in inspect.signature(report.merge_review).parameters else {}
            report.merge_review(value,question,{'owner-test':decision},**kwargs)
        merge(scenario,spec,'a'*64)
        self.assertEqual(scenario['outcome'],'pass')
        for field in ('hash','question','id','turn_id','reply'):
            altered=copy.deepcopy(scenario);question=copy.deepcopy(spec);recording='a'*64
            if field=='hash':recording='b'*64
            elif field=='question':question['review']='Does it answer the energy question?'
            elif field=='reply':altered['turns'][0]['reply']='Please identify the item and the change you want.'
            elif field=='id':altered['turns'][0]['id']='other-step'
            else:altered['turns'][0]['entry']['turn_id']='en_other'
            merge(altered,question,recording)
            self.assertEqual(altered['outcome'],'needs_review',field)
            self.assertNotIn('semantic_review',altered)

    def test_review2_provenance_250_independent_items_and_plans(self):
        before=state();before['goals']['goals']={'metrics':[{'id':'x_servings','unit':'servings'}]}
        before['days']['today']['date']='2026-11-27';before['days']['today']['items']=[]
        after=copy.deepcopy(before)
        item={'item_id':'new','date':'2026-11-27','food':{'item':'Drink','kind':'drink','portion_g':None,
              'volume_ml':100,'nutrients':[100,1,2,3,0,2,0,0,0,0],'custom':{'x_servings':1}}}
        after['days']['today']['items']=[item]
        for field,truth,wrong,symbol in [('x_servings',1,9,'servings'),('water_ml',100,900,'ml')]:
            text,entry,art=bound('item.log_1.'+field,truth,symbol)
            art['receipt']['food']['changes']=[{'op_id':'log','kind':'add','before':None,'after':copy.deepcopy(item)}]
            checks.check_numbers(text,entry,after,{},before,art)
            text,entry,art=bound('item.log_1.'+field,wrong,symbol)
            wrong_item=copy.deepcopy(item)
            if field=='water_ml':wrong_item['food']['volume_ml']=wrong
            else:wrong_item['food']['custom'][field]=wrong
            art['receipt']['food']['changes']=[{'op_id':'log','kind':'add','before':None,'after':wrong_item}]
            with self.assertRaises(checks.CheckError):checks.check_numbers(text,entry,after,{},before,art)
        text,entry,art=bound('plan.compare.kcal',420,'kcal')
        art['receipt']['plans']=[{'op_id':'compare','id':'p','items':[{'nutrients':[100]}],
            'totals':{'values':{'kcal':420},'unknown':{'kcal':0}}}]
        with self.assertRaises(checks.CheckError):checks.check_numbers(text,entry,before,{},before,art)
        text,entry,art=bound('plan.compare.kcal',100,'kcal')
        plan={'op_id':'compare','id':'p','items':[{'nutrients':[100]},{'nutrients':[None]}],
            'totals':{'values':{'kcal':100},'unknown':{'kcal':0}}}
        art['receipt']['plans']=[plan]
        with self.assertRaises(checks.CheckError):checks.check_numbers(text,entry,before,{},before,art)
        text,entry,unknown=bound('plan.compare.kcal',None,'kcal');plan['totals']['unknown']['kcal']=1
        unknown['receipt']['plans']=[plan]
        checks.check_numbers(text,entry,before,{},before,unknown)

    def test_review2_execution_163_refusal_is_not_an_answer(self):
        record,_,current=observation();receipt=record['artifacts']['receipt']
        turn=run.load_scenarios(HERE/'scenarios',['answer-during-interview'])[0]['turns'][1]
        record['request'][2]['text']=turn['send']['text'];receipt['input']['text']=turn['send']['text']
        text='I could not make that change. Nothing was changed.'
        receipt.update(outcome='refused');receipt['reply'].update(origin='interface',text=text,selected_key=None,source_turn_id=None)
        record['entry'].update(outcome='refused',reply={'origin':'interface','text':text})
        with self.assertRaisesRegex(checks.CheckError,'successful model-origin'):
            run.judge_turn(record,turn,current,charged(current,turn),{},current,{})
        turn['expect']['interface_outcomes']=['refused']
        run.judge_turn(record,turn,current,charged(current,turn),{},current,{})

    def test_review2_run_953_scenario_override_and_launch_validation(self):
        directory=self.temp();path,config=valid_configuration(directory)
        for key,value in [('codex_home','/var/lib/fuel/codex'),('codex_bin','/bin/true'),('accounts_root','/tmp')]:
            altered=dict(config,**{key:value})
            path.write_text(''.join(k+' = '+json.dumps(v)+'\n' for k,v in altered.items()))
            instance=run.Instance('/fake',path,directory,{},run.Redactor())
            with mock.patch.object(run.subprocess,'Popen') as launch:
                with self.assertRaises(checks.CheckError):instance.start(None)
                launch.assert_not_called()
            with self.assertRaises(checks.CheckError):
                run.scenario_configuration(config,{'requires_config':{key:value}},directory)
        effective=run.scenario_configuration(config,{'requires_config':{'goal_proposal_ttl':'1s'}},directory)
        self.assertEqual(effective['goal_proposal_ttl'],'1s')
        self.assertEqual(effective['codex_home'],'/home/johannes/.codex-olli')

    def test_review2_run_428_repeat_accept_without_snapshot(self):
        record,_,current=observation();receipt=record['artifacts']['receipt']
        creation=fixture('receipts','goal-proposal');proposal=creation['proposals']['snapshots'][0]
        current['goals']={'goals':proposal['document'],'revision':'a'*64}
        current['metadata']['consumer.goal_proposal/1']=None
        card=fixture('feed','proposal-accepted')['blocks'][0]
        receipt['goals']={'before':{'document':None,'revision':'a'*64},'after':{'document':None,'revision':'a'*64}}
        receipt['execution'].update(attempts=0,calls=[])
        receipt['quota'].update(turns=0,photos=0)
        receipt['reply'].update(origin='interface',text='',selected_key=None,branches=None,source_turn_id=None)
        receipt['input'].update(text='',proposal_action={'proposal_id':proposal['proposal_id'],'action':'accept'})
        record.update(model_calls=0,transport_attempts=0,request=['POST','/fuel/log',{'proposal_action':receipt['input']['proposal_action']},[]])
        record['entry'].update(reply={'origin':'interface','text':''},blocks=[card])
        turn=run.load_scenarios(HERE/'scenarios',['duplicate-accept'])[0]['turns'][-1]
        history={'change':{'entry':fixture('feed','proposal-pending'),'artifacts':{'receipt':creation}}}
        self.assertEqual(receipt['proposals']['snapshots'],[])
        run.judge_turn(record,turn,current,copy.deepcopy(current),{},current,history)
        self.assertEqual(checks.proposal_document(record['entry'],current,record['artifacts'],history=history),proposal['document'])

    def test_review2_execution_228_revert_committed_effects(self):
        record,_,before=observation();receipt=record['artifacts']['receipt']
        original=fixture('receipts','food-repair')['food']['changes'][0]['after']
        before['days']['today'].update(date=original['date'],items=[copy.deepcopy(original)],snapshot={})
        after=copy.deepcopy(before);after['days']['today']['items']=[]
        receipt['food']['changes']=[{'op_id':'undo','kind':'remove','before':original,'after':None}]
        receipt['execution'].update(attempts=0,calls=[]);receipt['quota'].update(turns=0,photos=0)
        receipt['reply'].update(origin='interface',text='Removed Banana (120 g).',selected_key=None,branches=None,source_turn_id=None)
        receipt['input']['text']=''
        record.update(model_calls=0,transport_attempts=0,request=['POST','/fuel/turn/old/revert',{},[]])
        record['entry']['reply']={'origin':'interface','text':receipt['reply']['text']}
        turn={'action':'revert','expect':{'items':'changed','goals':'unchanged','restore_seed':True,'model_calls_exact':0}}
        run.judge_turn(record,turn,before,after,{},after,{})
        with self.assertRaises(checks.CheckError):run.judge_turn(record,turn,before,before,{},after,{})

    def test_review2_run_557_stops_separate_wrapper_and_model_groups(self):
        directory=self.temp();pidfile=directory/'pids';registry=directory/'model-groups.jsonl'
        program='''import os,signal,time,pathlib,sys,json,fcntl
def register_process(path,pid):
 fields=pathlib.Path('/proc/'+str(pid)+'/stat').read_text().rsplit(')',1)[1].split()
 value={'pid':pid,'pgid':int(fields[2]),'session':int(fields[3]),'start_ticks':int(fields[19]),
        'boot_id':pathlib.Path('/proc/sys/kernel/random/boot_id').read_text().strip()}
 with open(path,'a') as stream:
  fcntl.flock(stream,fcntl.LOCK_EX)
  stream.write(json.dumps(value)+'\\n')
wrapper=os.fork()
if wrapper:
 time.sleep(30)
else:
 os.setpgid(0,0)
 signal.signal(signal.SIGTERM,signal.SIG_IGN)
 register_process(sys.argv[3],os.getpid())
 model=os.fork()
 if model:
  pathlib.Path(sys.argv[2]).write_text(str(os.getpid())+' '+str(model))
  time.sleep(30)
 else:
  os.setsid()
  register_process(sys.argv[3],os.getpid())
  time.sleep(30)
'''
        leader=subprocess.Popen([sys.executable,'-B','-c',program,str(HERE),str(pidfile),str(registry)],start_new_session=True)
        self.addCleanup(ReviewTests.kill_group,leader.pid)
        deadline=time.monotonic()+3
        while (not pidfile.exists() or not registry.exists() or len(registry.read_text().splitlines())<2) and time.monotonic()<deadline:time.sleep(.01)
        self.assertTrue(pidfile.exists())
        wrapper,model=map(int,pidfile.read_text().split())
        self.addCleanup(ReviewTests.kill_group,wrapper);self.addCleanup(ReviewTests.kill_group,model)
        self.assertNotEqual(os.getpgid(wrapper),leader.pid)
        self.assertNotEqual(os.getpgid(model),os.getpgid(wrapper))
        instance=run.Instance('/fake','config',directory,{},run.Redactor());instance.process=leader
        instance.stop()
        deadline=time.monotonic()+1
        while time.monotonic()<deadline:
            living=[p for p in (wrapper,model) if (Path('/proc')/str(p)/'stat').exists() and
                    (Path('/proc')/str(p)/'stat').read_text().rsplit(')',1)[1].split()[0]!='Z']
            if not living:break
            time.sleep(.01)
        self.assertFalse(living)

    def test_review2_provenance_117_c2_units_and_factors(self):
        current=state();current['goals']={'revision':'a'*64,'goals':{'energy':{'mode':'fixed','baseline_kcal':1400},
            'metrics':[{'id':'x_serving_g','unit':'servings'}],
            'targets':[{'metric':'alcohol_g','kind':'floor','value':{'energy_frac':.01}},
                       {'metric':'x_serving_g','kind':'floor','value':{'abs':2}}]}}
        for key,unit,value,text in [('target.alcohol_g.value','g',2,'2 g'),('target.x_serving_g.value','servings',2,'2')]:
            rendered,entry,art=bound(key,value,unit,text)
            checks.check_numbers(rendered,entry,current,{},current,art)
        for metric,factor in {'protein_g':4,'carbs_g':4,'net_carbs_g':4,'sugar_g':4,'fat_g':9,'sat_fat_g':9,'alcohol_g':7}.items():
            self.assertEqual(provenance.evaluated({'metric':metric,'value':{'energy_frac':.01}},current['goals']['goals'],current),14/factor)

    def test_review2_no_repeat_51_includes_current_activity(self):
        scenario=run.load_scenarios(HERE/'scenarios',['no-repeat-profile-question'])[0]
        options=scenario['turns'][1]['expect']['reply'];current=state()
        receipt=fixture('receipts','small-talk')
        receipt['normalized_operations']=[{'op_id':'ask','kind':'ask','payload':{'purpose':'goal_facts','missing':['activity'],'choices':[]}}]
        entry={'reply':{'origin':'model','text':'Here are your goals.'},'reply_provenance':[]}
        with self.assertRaisesRegex(checks.CheckError,'clarification'):
            checks.check({'items':'unchanged','reply':options},current,current,entry,1,{},artifacts={'receipt':receipt})

    def test_review2_rejudge_76_binds_input_contents(self):
        for kind in ('seed','media','canned'):
            directory=self.temp();suite=directory/'suite';suite.mkdir();run_dir=suite/'runs'/'recorded';run_dir.mkdir(parents=True)
            fixtures=suite/'fixtures';fixtures.mkdir();spec_dir=suite/'scenarios';spec_dir.mkdir()
            seedfile=fixtures/'owner-goals.json';seedfile.write_text('{}')
            mediafile=suite/'image';mediafile.write_bytes(b'image one')
            answer=suite/'answer.json';answer.write_text('{}')
            run.write_json(suite/'fixtures.json',{'media':{'sample':{'path':str(mediafile),'sha256':run.digest(mediafile)}}})
            spec=copy.deepcopy(run.load_scenarios(HERE/'scenarios',['owner-test'])[0]);spec.pop('review',None);spec['seed']='adult-current-goals'
            record,turn,current=observation()
            if kind=='media':
                spec['turns'][0]['send']['photos']=['sample'];turn['send']['photos']=['sample']
                record['artifacts']['receipt']['quota']['photos']=1
            if kind=='canned':spec['turns'][0]['model_control']={'call':1,'mode':'canned','answer':str(answer)}
            record.update(id=spec['turns'][0]['id'],state_before=current,state_after=charged(current,turn),outcome='pass')
            with mock.patch.object(run,'HERE',suite),mock.patch.object(seeds,'FIXTURES',fixtures):
                run.write_json(spec_dir/'owner-test.json',spec)
                inputs={'seed_implementation':run.digest(seeds.__file__),'seed_files':{'owner-goals.json':run.digest(seedfile)},
                        'media':{'sample':run.digest(mediafile)} if kind=='media' else {},
                        'model_answers':{spec['turns'][0]['id']:run.digest(answer)} if kind=='canned' else {}}
                saved={'id':spec['id'],'category':spec['category'],'specification':spec,'input_sha256':inputs,
                       'seed_state':current,'features':['unified_chat_v1'],'outcome':'pass','turns':[record]}
                run.write_json(run_dir/'report.json',{'version':1,'manifest':{'fallbacks':run.load_fallbacks()},'scenarios':[saved]})
                self.assertEqual(rejudge.rejudge(run_dir,spec_dir)['scenarios'][0]['outcome'],'pass',kind)
                changed={'seed':seedfile,'media':mediafile,'canned':answer}[kind];changed.write_text('changed contents')
                result=rejudge.rejudge(run_dir,spec_dir)['scenarios'][0]
                self.assertEqual(result['outcome'],'incomplete',kind)
                self.assertEqual(result['error'],'specification changed')

    def test_review2_selftest_130_honours_tmpdir(self):
        base=Path(tempfile.gettempdir())
        with mock.patch.object(tempfile,'TemporaryDirectory',wraps=tempfile.TemporaryDirectory) as make:
            path=self.temp()
        self.assertNotIn('dir',make.call_args.kwargs)
        self.assertEqual(path.parent,base)


if __name__=='__main__':
    with mock.patch.object(socket,'socket',side_effect=AssertionError('sockets are forbidden in selftest')):
        unittest.main(verbosity=2)
