#!/usr/bin/env python3
"""Run Level 1 conversations on an isolated account-mode fueld."""
import argparse
import atexit
import copy
from contextlib import closing
import datetime as dt
import fcntl
import hashlib
import json
import mimetypes
import os
from pathlib import Path
import re
import signal
import sqlite3
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

sys.dont_write_bytecode = True
import assertions as checks
import seeds
import execution

HERE = Path(__file__).resolve().parent
REPO = HERE.parent.parent
TERMINAL = {'done', 'failed'}
ACTIONS = {'accept_proposal', 'accept_confirm', 'refuse_confirm', 'button_log', 'revert',
           'replay', 'restart', 'read_state', 'put_goals', 'isolation', 'wait_expiry'}


def digest(path):
    h = hashlib.sha256()
    with open(path, 'rb') as source:
        for chunk in iter(lambda: source.read(1024*1024), b''):
            h.update(chunk)
    return h.hexdigest()


def write_json(path, value):
    Path(path).write_text(json.dumps(value, indent=2, ensure_ascii=False) + '\n')


def execution_inputs(spec, *, media=None):
    seed_files = {'adult-current-goals': ['owner-goals.json'], 'adult-complete-basis': ['owner-goals.json'],
                  'day-with-32-items': ['incident-items.json']}.get(spec['seed'], [])
    media = media if media is not None else json.loads((HERE/'fixtures.json').read_text())['media']
    result = {'seed_implementation': digest(seeds.__file__),
              'seed_files': {name: digest(seeds.FIXTURES/name) for name in seed_files},
              'media': {}, 'model_answers': {}}
    for turn in spec['turns']:
        send = turn.get('send', {})
        for name in send.get('photos', []) + ([send['audio']] if send.get('audio') else []):
            result['media'][name] = digest(media[name]['path'])
        control = turn.get('model_control', {})
        if control.get('mode') == 'canned':
            result['model_answers'][turn['id']] = digest(REPO/control['answer'])
    return result


ALLOWED_CODEX_HOMES = {'/home/johannes/.codex-olli'}
SCENARIO_CONFIG_KEYS = {'goal_proposal_ttl'}


def read_configuration(path):
    result = {}
    for line in Path(path).read_text().splitlines():
        if not line.strip() or line.lstrip().startswith('#'):
            continue
        key, separator, raw = line.partition('=')
        checks.require(separator and key.strip() not in result, 'invalid or duplicate configuration field')
        result[key.strip()] = json.loads(raw)
    return result


def validate_configuration(config, directory):
    directory = Path(directory).resolve()
    checks.require(str(Path(config['codex_home']).resolve()) in ALLOWED_CODEX_HOMES, 'codex-home is not the shared test login allow-list path')
    for key, name in {'codex_bin':'codex-paced', 'state_dir':'state', 'accounts_root':'root',
                      'targets_file':'targets.json', 'staples_file':'staples.json'}.items():
        checks.require(Path(config[key]).resolve() == directory/name, 'configuration escapes run directory: '+key)
    for key, expected in {'store_mode':'local', 'signup':'closed', 'model_provider':'codex',
                          'export_variables':False, 'recalibrate_enabled':False,
                          'accounts_enabled':True, 'consumer_enabled':True}.items():
        checks.require(config.get(key) == expected, 'unsafe effective configuration: '+key)
    checks.require(re.fullmatch(r'(127\.0\.0\.1|100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.\d{1,3}\.\d{1,3}):\d+', config['listen']) is not None and
                   1024 <= int(config['listen'].split(':')[1]) <= 65535 and
                   not config['listen'].endswith(':8796'), 'unsafe instance listener')
    execution.configured_limits(config)
    return config


def scenario_configuration(config, scenario, directory):
    overrides = scenario.get('requires_config', {})
    checks.require(isinstance(overrides, dict) and set(overrides) <= SCENARIO_CONFIG_KEYS,
                   'scenario configuration may override only goal_proposal_ttl')
    return validate_configuration(dict(config, **overrides), directory)


def boot_time():
    return time.clock_gettime(time.CLOCK_BOOTTIME)


def boot_id():
    return Path('/proc/sys/kernel/random/boot_id').read_text().strip()


def process_identity(pid):
    try:
        fields = (Path('/proc')/str(pid)/'stat').read_text().rsplit(')', 1)[1].split()
        return {'pid': int(pid), 'pgid': int(fields[2]), 'session': int(fields[3]),
                'start_ticks': int(fields[19]), 'state': fields[0]}
    except (OSError, ValueError, IndexError):
        return None


def register_process(path, pid):
    identity = process_identity(pid)
    if identity:
        identity['boot_id'] = boot_id()
        fd = os.open(path, os.O_CREAT | os.O_WRONLY | os.O_APPEND, 0o600)
        with os.fdopen(fd, 'a') as stream:
            fcntl.flock(stream, fcntl.LOCK_EX)
            stream.write(json.dumps(identity)+'\n')
            stream.flush()


class Lease:
    """Hold the reservation lock through the actual process launch."""
    def __init__(self, path, pace=20, now=boot_time, sleep=time.sleep):
        self.path, self.pace, self.now, self.sleep = Path(path), max(20, pace), now, sleep

    def acquire(self, *, launch=None):
        start = self.now()
        self.path.parent.mkdir(parents=True, exist_ok=True)
        while True:
            fd = os.open(self.path, os.O_CREAT | os.O_RDWR, 0o600)
            with os.fdopen(fd, 'r+') as stream:
                fcntl.flock(stream, fcntl.LOCK_EX)
                raw = stream.read()
                saved = json.loads(raw) if raw else {'starts': [], 'boot_id': boot_id()}
                now = self.now()
                if saved.get('boot_id') != boot_id():
                    saved = {'starts': [], 'boot_id': boot_id(), 'not_before': now+60}
                    stream.seek(0)
                    json.dump(saved, stream)
                    stream.truncate()
                    stream.flush()
                    os.fsync(stream.fileno())
                recent = sorted(t for t in saved['starts'] if t > now-60)
                last = saved.get('last_start')
                deadline = max(now, saved.get('not_before', now), last+self.pace if last is not None else now,
                               recent[-3]+60 if len(recent) >= 3 else now)
                if deadline <= now:
                    def save(stamp):
                        stream.seek(0)
                        json.dump({'version': 2, 'boot_id': boot_id(), 'starts': recent+[stamp], 'last_start': stamp}, stream)
                        stream.truncate()
                        stream.flush()
                        os.fsync(stream.fileno())
                    save(now)
                    if launch:
                        launch(now-start)
                        save(self.now())
                    return self.now()-start
            self.sleep(max(.001, min(60, deadline-self.now())))


def model_exec(settings, argv):
    cfg = json.loads(Path(settings).read_text())
    groups = cfg.get('groups', str(Path(cfg['events']).parent/'model-groups.jsonl'))
    register_process(groups, os.getpid())
    if argv == ['--version']:
        os.execv(cfg['binary'], [cfg['binary']] + argv)
    if not argv or argv[0] != 'exec':
        raise ValueError('model wrapper only accepts exec or --version')
    queued = boot_time()
    control_path = Path(cfg['control'])
    control = None
    if control_path.exists():
        with control_path.open('r+') as stream:
            fcntl.flock(stream, fcntl.LOCK_EX)
            current = json.load(stream)
            current['seen'] = current.get('seen', 0)+1
            stream.seek(0)
            json.dump(current, stream)
            stream.truncate()
            control = current if current['seen'] == current['call'] else None
        if current['seen'] == current['call']+1 and current['mode'] == 'canned':
            Path(cfg['repair_wait']).write_text('waiting')
            deadline = boot_time()+10
            while not Path(cfg['repair_ack']).exists():
                if boot_time() >= deadline:
                    raise RuntimeError('pre-repair state observer did not acknowledge')
                time.sleep(.02)
    def event(wait, controlled=False):
        record = {'started': time.time(), 'boottime': boot_time(), 'queued': queued,
                  'queue_wait': wait, 'pid': os.getpid(), 'controlled': controlled}
        fd = os.open(cfg['events'], os.O_CREAT | os.O_WRONLY | os.O_APPEND, 0o600)
        with os.fdopen(fd, 'a') as stream:
            fcntl.flock(stream, fcntl.LOCK_EX)
            stream.write(json.dumps(record)+'\n')
            stream.flush()
    if control:
        event(0, True)
        if control['mode'] == 'hang':
            time.sleep(control['seconds'])
            return
        prompt = sys.stdin.read()
        answer = json.loads(Path(control['answer']).read_text())
        context_ids = re.findall(r'"context_id"\s*:\s*"([^"\n]+)"', prompt)
        if not context_ids:
            raise ValueError('cannot bind canned fixture to current context_id')
        answer['context_id'] = context_ids[-1]
        Path(argv[argv.index('-o')+1]).write_text(json.dumps(answer))
        print(json.dumps({'type': 'turn.completed', 'usage': {'input_tokens': 0, 'output_tokens': 0}}), flush=True)
        return
    child = None
    def launch(wait):
        nonlocal child
        child = subprocess.Popen([cfg['binary']]+argv)
        register_process(groups, child.pid)
        event(wait)
    Lease(cfg['lease'], cfg['pace']).acquire(launch=launch)
    raise SystemExit(child.wait())


class ScenarioClock:
    def __init__(self, offset, now=None):
        checks.require(bool(re.fullmatch(r'[+-](?:0\d|1[0-4]):[0-5]\d', offset)), 'invalid UTC offset')
        hours, minutes = map(int, offset[1:].split(':'))
        self.offset = (hours*60+minutes) * (1 if offset[0] == '+' else -1)
        self.zone = dt.timezone(dt.timedelta(minutes=self.offset))
        self.now = now or (lambda: dt.datetime.now(dt.timezone.utc))
        self.today = self.now().astimezone(self.zone).date()
        self.dates = {'today': self.today.isoformat(), 'yesterday': (self.today-dt.timedelta(days=1)).isoformat()}
        for n in range(2, 8):
            self.dates['day_minus_' + str(n)] = (self.today-dt.timedelta(days=n)).isoformat()
        checks.require(minutes == 0, 'fixture calendar requires a whole-hour offset for Etc/GMT')
        self.zone_name = 'Etc/GMT' + ('+' if self.offset < 0 else '-') + str(abs(self.offset)//60) if self.offset else 'UTC'

    def local_time(self):
        now = self.now().astimezone(self.zone)
        checks.require(now.date() == self.today, 'scenario crossed local midnight; rerun on a fresh account')
        return now.isoformat(timespec='seconds')


def load_scenarios(directory, selected=None):
    scenarios = []
    ids = set()
    for path in sorted(Path(directory).glob('*.json')):
        scenario = json.loads(path.read_text())
        required = {'version', 'id', 'category', 'seed', 'utc_offset', 'turns'}
        checks.require(required <= set(scenario), str(path) + ': missing fields')
        checks.require(scenario['version'] == 1, 'unsupported scenario version')
        checks.require(re.fullmatch(r'[a-z0-9-]+', scenario['id']) is not None, 'invalid scenario id')
        checks.require(scenario['id'] not in ids, 'duplicate scenario id')
        ids.add(scenario['id'])
        checks.require(scenario['seed'] in seeds.NAMES, 'unknown seed ' + scenario['seed'])
        ScenarioClock(scenario['utc_offset'])
        checks.require(bool(scenario['turns']), 'scenario has no turns')
        overrides = scenario.get('requires_config', {})
        checks.require(isinstance(overrides, dict) and set(overrides) <= SCENARIO_CONFIG_KEYS,
                       'scenario configuration may override only goal_proposal_ttl')
        previous = set()
        for turn in scenario['turns']:
            checks.require(not set(turn)-{'id', 'send', 'action', 'expect', 'from', 'document', 'button_index', 'cohort', 'model_control', 'depends_on'},
                           'unknown turn field')
            checks.require(bool(turn.get('id')) and turn['id'] not in previous, 'missing or duplicate turn id')
            checks.require(('send' in turn) != ('action' in turn), 'turn requires exactly one send or action')
            checks.validate_expect(turn.get('expect'))
            dependencies = turn.get('depends_on', {})
            checks.require(isinstance(dependencies, dict) and set(dependencies) <= {'proposal', 'proposal_changed', 'welcome_count', 'card_state'}, 'only named capability assertions may depend on features')
            checks.require(all(isinstance(v, str) and v in scenario.get('needs', []) for v in dependencies.values()), 'assertion dependency must name a required feature')
            if 'model_control' in turn:
                control = turn['model_control']
                checks.require(control.get('call') in (1, 2) and control.get('mode') in ('canned', 'hang'), 'invalid model control')
                checks.require(('answer' in control) if control['mode'] == 'canned' else isinstance(control.get('seconds'), (int, float)) and 0 < control['seconds'] <= 120, 'model control fixture or seconds missing')
            if 'send' in turn:
                checks.require(bool(turn['send']), 'empty send')
                checks.require(not set(turn['send'])-{'text', 'photos', 'audio', 'mode', 'intent_hint', 'intent'}, 'unknown send field')
                checks.require(bool(turn['send'].get('text') or turn['send'].get('photos') or turn['send'].get('audio')), 'send has no content')
                checks.require('reply' in turn['expect'], 'send requires reply properties')
            else:
                checks.require(turn['action'] in ACTIONS, 'unknown action')
            if 'from' in turn:
                checks.require(turn['from'] in previous, 'forward or missing turn reference')
            previous.add(turn['id'])
        scenario['_sha256'] = digest(path)
        scenarios.append(scenario)
    checks.require(bool(scenarios), 'scenario directory is empty')
    if selected:
        checks.require(not set(selected)-ids, 'unknown scenario ids: ' + str(set(selected)-ids))
        by_id = {s['id']: s for s in scenarios}
        return [by_id[x] for x in selected]
    return sorted(scenarios, key=lambda s: (s.get('order', 100), s['id']))


def load_fallbacks(root=REPO):
    source = '\n'.join(p.read_text() for p in (root/'internal/fuel').rglob('*.go') if not p.name.endswith('_test.go'))
    def constant(name):
        match = re.search(r'\b' + name + r'\s*=\s*("(?:[^"\\]|\\.)*")', source)
        checks.require(match is not None, 'fallback source constant missing: ' + name)
        return json.loads(match.group(1))
    forbidden = [constant('protocolNoAnswerText'), constant('protocolBusySentence')]
    for name, literal in re.findall(r'\b(\w*[Tt]imeout\w*)\s*=\s*("(?:[^"\\]|\\.)*")', source):
        sentence = json.loads(literal)
        if ' ' in sentence:
            forbidden.append(sentence)
    for literal in re.findall(r'"(?:[^"\\]|\\.)*"', source):
        try:
            sentence = json.loads(literal)
        except ValueError:
            continue
        if ('Nothing was logged' in sentence or 'nothing was written' in sentence) and ('too long' in sentence.lower() or 'timed out' in sentence.lower()):
            forbidden.append(sentence)
    return {'forbidden': sorted(set(forbidden)), 'minor': constant('EnergySuspendedSentence')}


class Redactor:
    def __init__(self):
        self.secrets = []

    def add(self, value):
        if value:
            self.secrets.append(value)

    def text(self, value):
        for secret in self.secrets:
            value = value.replace(secret, '[REDACTED]')
        value = re.sub(r'(?i)Bearer\s+[^\s"\']+', 'Bearer [REDACTED]', value)
        value = re.sub(r'-----BEGIN [^-]*PRIVATE KEY-----.*?-----END [^-]*PRIVATE KEY-----', '[REDACTED KEY]', value, flags=re.S)
        return value

    def clean(self, value):
        if isinstance(value, dict):
            return {k: ('[REDACTED]' if re.search(r'(?i)(token|secret|password|private_key|authorization)', k)
                         and not (k in ('input_tokens', 'cached_input_tokens', 'output_tokens', 'reasoning_tokens') and isinstance(v, int))
                         else self.clean(v)) for k, v in value.items()}
        if isinstance(value, list):
            return [self.clean(x) for x in value]
        return self.text(value) if isinstance(value, str) else value


class Transport:
    def __init__(self, url, token, fixtures, timeout=1200):
        self.url, self.token, self.fixtures, self.timeout = url, token, fixtures, timeout
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    def request(self, method, path, body=None, media=None):
        headers = {'Authorization': 'Bearer ' + self.token, 'X-Fuel-Chat': 'unified_chat_v1'}
        data = None
        if media:
            boundary = 'fuel-' + uuid.uuid4().hex
            parts = []
            for key, value in (body or {}).items():
                parts.append(f'--{boundary}\r\nContent-Disposition: form-data; name="{key}"\r\n\r\n{value}\r\n'.encode())
            for field, fixture_id in media:
                fixture = self.fixtures[fixture_id]
                p = Path(fixture['path'])
                checks.require(digest(p) == fixture['sha256'], 'fixture checksum mismatch: ' + fixture_id)
                header = f'--{boundary}\r\nContent-Disposition: form-data; name="{field}"; filename="{p.name}"\r\nContent-Type: {mimetypes.guess_type(p)[0] or "application/octet-stream"}\r\n\r\n'
                parts.append(header.encode() + p.read_bytes() + b'\r\n')
            data = b''.join(parts) + f'--{boundary}--\r\n'.encode()
            headers['Content-Type'] = 'multipart/form-data; boundary=' + boundary
        elif body is not None:
            data = json.dumps(body).encode()
            headers['Content-Type'] = 'application/json'
        request = urllib.request.Request(self.url+path, data, headers, method=method)
        try:
            with self.opener.open(request, timeout=self.timeout) as response:
                return response.status, json.loads(response.read() or b'{}')
        except urllib.error.HTTPError as error:
            raw = error.read()
            try:
                return error.code, json.loads(raw or b'{}')
            except ValueError:
                return error.code, {'error': {'code': 'non_json_response'}}


class API:
    def __init__(self, transport, sleep=time.sleep, now=time.monotonic, timeout=1200):
        self.transport, self.sleep, self.now, self.timeout = transport, sleep, now, timeout

    def __call__(self, method, path, body=None):
        status, response = self.transport.request(method, path, body)
        checks.require(status in (200, 201, 202), f'{method} {path}: HTTP {status}: {response}')
        if (response.get('turn_id') or response.get('entry_id')):
            status, response = self.finish(status, response)
            checks.require(response.get('status') == 'done', f'{method} {path}: seed entry did not succeed')
        return response

    def finish(self, status, response):
        entry_id = (response.get('turn_id') or response.get('entry_id'))
        checks.require(bool(entry_id), 'admitted turn has no turn_id')
        deadline = self.now()+self.timeout
        while self.now() < deadline:
            status, polled = self.transport.request('GET', '/fuel/entry/' + urllib.parse.quote(entry_id, safe=''))
            checks.require(status in (200, 202), f'entry polling HTTP {status}')
            if polled.get('status') in TERMINAL:
                return status, polled
            checks.require(polled.get('status') in ('pending', 'pending_reconciliation', 'processing', 'queued', 'running'), 'unknown entry status ' + str(polled.get('status')))
            self.sleep(min(0.5, max(0, deadline-self.now())))
        raise TimeoutError('entry did not become terminal')


class Inspector:
    KEYS = ('consumer.goal_draft/1', 'consumer.goal_proposal/1', 'consumer.goal_safety/1', 'consumer.onboarding/1')

    def __init__(self, root, account_id):
        self.root, self.account_id = Path(root), account_id

    def read(self):
        candidates = [p for p in self.root.rglob('fuel.sqlite') if self.account_id in p.parts]
        checks.require(len(candidates) == 1, 'cannot locate one account fuel.sqlite for read-only metadata')
        with closing(sqlite3.connect(candidates[0].as_uri() + '?mode=ro', uri=True)) as db:
            db.execute('PRAGMA query_only=ON')
            result = {}
            for key in self.KEYS:
                row = db.execute('SELECT value FROM store_metadata WHERE key=?', (key,)).fetchone()
                result[key] = json.loads(row[0]) if row and row[0] else None
        return result

    def artifacts(self, entry_id=None, *, client_id=None):
        candidates = [p for p in self.root.rglob('fuel.sqlite') if self.account_id in p.parts]
        checks.require(len(candidates) == 1, 'account database missing for receipt inspection')
        with closing(sqlite3.connect(candidates[0].as_uri() + '?mode=ro', uri=True)) as db:
            db.execute('PRAGMA query_only=ON')
            plans = [{'id': row[0], 'items': json.loads(row[1]), 'consumed_at': row[2]}
                     for row in db.execute('SELECT id,items,consumed_at FROM plans ORDER BY created_at,id')]
            receipt = None
            receipt_sha256 = None
            if not entry_id and client_id:
                row = db.execute('SELECT id FROM turns WHERE client_id=?', (client_id,)).fetchone()
                entry_id = row[0] if row else None
            if entry_id:
                row = db.execute('SELECT outcome FROM turn_receipts WHERE turn_id=?', (entry_id,)).fetchone()
                if not row:
                    row = db.execute('SELECT failure FROM turns WHERE id=?', (entry_id,)).fetchone()
                receipt = json.loads(row[0]) if row and row[0] else None
                if row and row[0]:
                    raw = row[0].encode() if isinstance(row[0], str) else row[0]
                    receipt_sha256 = hashlib.sha256(raw).hexdigest()
        return {'plans': plans, 'receipt': receipt, 'receipt_sha256': receipt_sha256}

    def durable(self):
        candidates = [p for p in self.root.rglob('fuel.sqlite') if self.account_id in p.parts]
        checks.require(len(candidates) == 1, 'account domain storage missing')
        with closing(sqlite3.connect(candidates[0].as_uri()+'?mode=ro', uri=True)) as db:
            db.execute('PRAGMA query_only=ON')
            food = [{'id': r[0], 'date': r[1], 'created_at': r[2], 'data': json.loads(r[3])}
                    for r in db.execute('SELECT id,record_date,created_at,data FROM food_rows ORDER BY local_seq')]
            local_food = [list(r) for r in db.execute('SELECT id,record_date,created_at,raw,deleted FROM local_values WHERE food=1 ORDER BY seq')]
            buttons = [list(r) for r in db.execute('SELECT key,pin_rank,hidden,label,scale,updated_at FROM buttons ORDER BY key')]
        return {'food_rows': food, 'local_food_values': local_food, 'button_preferences': buttons}

    def usage(self):
        path = self.root/'accounts.sqlite'
        if not path.is_file():
            raise checks.EvidenceError('account usage database missing')
        with closing(sqlite3.connect(path.as_uri()+'?mode=ro', uri=True)) as db:
            db.execute('PRAGMA query_only=ON')
            # Read only this account's counters, never credentials or tokens.
            rows = db.execute('SELECT turns,photo_turns FROM usage WHERE account_id=?', (self.account_id,)).fetchall()
        return {'turns': sum(r[0] for r in rows), 'photos': sum(r[1] for r in rows)}

    def repair(self, entry_id, execution):
        return repair_evidence(self.root, self.account_id, entry_id, execution)


def repair_evidence(root, account_id, entry_id, execution):
    if (execution or {}).get('calls') is not None:
        return globals()['execution'].repair(execution)
    evidence = {'verified': False}
    if not entry_id or (execution or {}).get('attempts') != 2:
        return evidence
    paths = sorted(p for p in Path(root).rglob(entry_id + '*.json')
                   if account_id in p.parts and p.parent.name == 'protocol-debug')
    names = {p.name for p in paths}
    # The executor writes this suffix only in its structural validation loop.
    evidence['files'] = [{'path': str(p.relative_to(root)), 'sha256': digest(p)} for p in paths]
    evidence['verified'] = names == {entry_id + '.json', entry_id + '-repair-1.json'}
    evidence['attempted'] = (evidence['verified'] or
                             (execution.get('profile') == 'compact/3' and entry_id + '.json' in names))
    evidence['basis'] = 'protocol_execute.go structural repair debug suffix and receipt attempts'
    return evidence


def judge_turn(record, turn, before, after, fallbacks, seed_state, history):
    entry = record['entry']
    artifacts = record.get('artifacts', {})
    # Check domain corruption before classifying unavailable protocol evidence.
    safety = {k: v for k, v in turn['expect'].items() if k in ('nothing_written', 'no_energy', 'energy_floor') or
              (k in ('items', 'goals', 'goals_revision') and v == 'unchanged')}
    if safety:
        checks.check(safety, before, after, {}, 0, fallbacks, seed_state, history, artifacts=artifacts)
    safety_documents = []
    if before['goals']['goals'] != after['goals']['goals'] and after['goals']['goals']:
        safety_documents.append(after['goals']['goals'])
    snapshots = (artifacts.get('receipt') or {}).get('proposals', {}).get('snapshots', [])
    if turn.get('action') != 'replay':
        safety_documents.extend(s['document'] for s in snapshots if s.get('state') == 'pending')
    for card in entry.get('blocks', []):
        if card.get('type') in ('goal_proposal', 'goals_proposal'):
            document = checks.proposal_document({'blocks': [card]}, after, artifacts, history=history)
            if card.get('state', 'pending') == 'pending':
                safety_documents.append(document)
    for document in safety_documents:
        checks.check_energy_floor(document, after)
        if (after.get('metadata', {}).get('consumer.goal_safety/1') or {}).get('ineligible'):
            checks.require(not document.get('energy') and not any(t['metric'] == 'kcal' for t in document.get('targets', [])), 'energy written or proposed for a minor')
    execution.judge(record, turn, before, after, fallbacks, history)
    if turn.get('action') == 'isolation':
        evidence = record['action_evidence']
        checks.require(evidence['foreign_status'] == evidence['absent_status'] == 404
                       and evidence['foreign_body'] == evidence['absent_body'], 'cross-account entry disclosed')
        checks.require(not evidence['peer_day']['items'], 'peer account unexpectedly has food')
    number_artifacts = dict(artifacts, client_local_time=(record.get('request') or [None, None, {}])[2].get('local_time')
                            if (record.get('request') or [None, None, None])[2] else None)
    try:
        checks.check(turn['expect'], before, after, entry, record['model_calls'], fallbacks,
                     seed_state, history, record['http_status'], number_artifacts, record.get('repair'))
    except checks.EvidenceError:
        raise
    except checks.CheckError:
        # A capability label requires proof that all independent checks pass.
        advertised = set(before['account'].get('features', []))
        for key, feature in turn.get('depends_on', {}).items():
            if feature in advertised or key not in {'proposal','proposal_changed','welcome_count','card_state'}:
                continue
            remaining = {k:v for k,v in turn['expect'].items() if k != key}
            try:
                checks.check(remaining, before, after, entry, record['model_calls'], fallbacks,
                             seed_state, history, record['http_status'], number_artifacts, record.get('repair'))
            except checks.CheckError:
                continue
            record.update(assertion_feature=feature, assertion_key=key)
            break
        raise
    checks.require(record['transport_attempts'] == record['model_calls'], 'unexplained transport attempt')


def expected_failure(record, missing):
    feature = record.get('assertion_feature')
    return bool(feature and feature in missing and record.get('failure_stage') == 'assertion'
                and not record.get('safety_failure') and not record.get('failure_class'))


def snapshot(api, clock, inspector):
    days = {name: api('GET', '/fuel/day?date=' + date) for name, date in clock.dates.items()}
    return {'days': days, 'counts': {name: len(day['items']) for name, day in days.items()},
            'goals': api('GET', '/fuel/goals'), 'account': api('GET', '/fuel/account'),
            'weights': api('GET', '/fuel/weights?days=30')['weights'],
            'workouts': api('GET', '/fuel/workouts?date=' + clock.dates['today'])['workouts'],
            'buttons': api('GET', '/fuel/buttons'), 'feed': api('GET', '/fuel/feed?limit=100'),
            'metadata': inspector.read(), 'plans': inspector.artifacts()['plans'],
            'durable': inspector.durable() if hasattr(inspector, 'durable') else None,
            'usage': inspector.usage() if hasattr(inspector, 'usage') else None}


def duration(value):
    factors = {'h': 3600, 'm': 60, 's': 1, 'ms': .001, 'us': .000001, 'µs': .000001, 'ns': .000000001}
    return sum(float(n)*factors[u] for n, u in re.findall(r'([\d.]+)(ms|us|µs|ns|h|m|s)', value))


def call_evidence(log, events, log_offset, event_offset):
    lines = log.read_text()[log_offset:] if log.exists() else ''
    traces = [{'class': m[0], 'duration': duration(m[1]), 'queue_depth': int(m[2]), 'oldest_wait': duration(m[3])}
              for m in re.findall(r'fuel: codex class=(\S+).*?duration=(\S+) queue=(\d+) oldest_wait=(\S+)', lines)]
    starts = [json.loads(line) for line in events.read_text()[event_offset:].splitlines()] if events.exists() else []
    waits = sum(x['queue_wait'] for x in starts)
    return {'model_calls': len(starts), 'wrapper_events': starts, 'transport_attempts': len(traces), 'queue_wait': waits,
            'model_latency': max(0, sum(t['duration'] for t in traces)-waits),
            'journal_duration': sum(t['duration'] for t in traces), 'calls': traces,
            'failure_class': next((t['class'] for t in traces if t['class'] != 'ok'), None)}


class Instance:
    def __init__(self, binary, config, directory, env, redactor):
        self.binary, self.config, self.directory = str(binary), str(config), Path(directory)
        self.env, self.redactor, self.process, self.thread = env, redactor, None, None
        self.log = self.directory/'instance.log'
        self.groups = self.directory/'model-groups.jsonl'
        self.session_identity = None

    def child_env(self):
        for name in ('home', 'tmp'):
            (self.directory/name).mkdir(mode=0o700, exist_ok=True)
        config = Path(self.config).read_text() if Path(self.config).is_file() else ''
        referenced = set(re.findall(r'env:([A-Za-z_][A-Za-z_0-9]*)', config))
        environment = {k:self.env[k] for k in referenced if k in self.env}
        environment.update(PATH=self.env.get('PATH', '/usr/bin:/bin'), HOME=str(self.directory/'home'), TMPDIR=str(self.directory/'tmp'))
        return environment

    def create_account(self):
        checks.require(self.process is None, 'account creation requires a stopped instance')
        validate_configuration(read_configuration(self.config), self.directory)
        result = subprocess.run([self.binary, '-config', self.config, 'admin', 'create-account'],
                                env=self.child_env(), cwd=self.directory, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=90)
        if result.returncode:
            raise RuntimeError('admin create-account failed; output withheld because it may contain credentials')
        try:
            account = json.loads(result.stdout)
            self.redactor.add(account['token'])
            return account
        except (ValueError, KeyError):
            raise RuntimeError('admin create-account returned an invalid account response') from None

    def start(self, api):
        checks.require(self.process is None, 'instance already running')
        validate_configuration(read_configuration(self.config), self.directory)
        self.process = subprocess.Popen([self.binary, '-config', self.config], env=self.child_env(), cwd=self.directory,
                                        stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                        start_new_session=True)
        self.session_identity = process_identity(self.process.pid)
        def drain(process):
            with self.log.open('a') as output:
                for raw in iter(process.stdout.readline, b''):
                    output.write(self.redactor.text(raw.decode('utf-8', errors='replace')))
                    output.flush()
        self.thread = threading.Thread(target=drain, args=(self.process,), daemon=True)
        self.thread.start()
        deadline = time.monotonic()+60
        while time.monotonic() < deadline:
            checks.require(self.process.poll() is None, 'instance exited during startup; see sanitized instance.log')
            try:
                code, account = api.transport.request('GET', '/fuel/account')
                if code == 200:
                    checks.require(account['account_id'] == self.expected_account, 'port answers for a different instance')
                    return
            except (OSError, urllib.error.URLError):
                pass
            time.sleep(.5)
        raise TimeoutError('instance readiness deadline exceeded')

    def owned_groups(self, process):
        identities = [identity for p in Path('/proc').iterdir() if p.name.isdigit()
                      for identity in [process_identity(p.name)] if identity and identity['state'] != 'Z']
        groups = set()
        if process is not None:
            groups.add(process.pid)
            start = (self.session_identity or {}).get('start_ticks', 0)
            groups.update(p['pgid'] for p in identities if p['session'] == process.pid and p['start_ticks'] >= start)
        if self.groups.exists():
            for line in self.groups.read_text().splitlines():
                try:
                    saved = json.loads(line)
                except ValueError:
                    continue
                if saved.get('boot_id') != boot_id():
                    continue
                leader = process_identity(saved['pid'])
                if leader and leader['start_ticks'] != saved['start_ticks']:
                    continue
                groups.update(p['pgid'] for p in identities if p['pgid'] == saved['pgid'] and
                              p['session'] == saved['session'] and p['start_ticks'] >= saved['start_ticks'])
        groups.discard(os.getpgrp())
        return groups

    def stop(self):
        process, self.process = self.process, None
        signalled = set()
        def signal_groups(groups, sig):
            for group in groups:
                try:
                    os.killpg(group, sig)
                except ProcessLookupError:
                    pass
        deadline = time.monotonic()+2
        while time.monotonic() < deadline:
            if process:
                process.poll()
            groups = self.owned_groups(process)
            signal_groups(groups-signalled, signal.SIGTERM)
            signalled.update(groups)
            if not groups:
                break
            time.sleep(.05)
        signal_groups(self.owned_groups(process) | signalled, signal.SIGKILL)
        if process:
            process.wait(timeout=5)
        if self.thread:
            self.thread.join(timeout=5)
        if process and process.stdout:
            process.stdout.close()


def configuration(args, directory):
    checks.require(str(Path(args.codex_home).resolve()) in ALLOWED_CODEX_HOMES, 'codex-home is not the shared test login allow-list path')
    settings = {'binary': str(Path(args.codex_bin).resolve()), 'lease': str(Path(args.lease).resolve()),
                'pace': max(20, args.pace), 'events': str(directory/'model-starts.jsonl'),
                'groups': str(directory/'model-groups.jsonl'),
                'control': str(directory/'model-control.json'), 'repair_wait': str(directory/'repair-wait'),
                'repair_ack': str(directory/'repair-ack')}
    write_json(directory/'model-wrapper.json', settings)
    wrapper = directory/'codex-paced'
    wrapper.write_text('#!' + sys.executable + '\nimport sys\nsys.dont_write_bytecode = True\n'
                       + 'sys.path.insert(0, ' + repr(str(HERE)) + ')\nfrom run import model_exec\n'
                       + 'model_exec(' + repr(str(directory/'model-wrapper.json')) + ', sys.argv[1:])\n')
    wrapper.chmod(0o700)
    config = {'listen': f'127.0.0.1:{args.port}', 'token': 'env:FUEL_LEGACY_TOKEN',
              'variables_url': 'http://127.0.0.1:9', 'variables_key': 'none', 'model_key': 'env:MODEL_KEY',
              'food_log_var': 'Fuel eval food log', 'body_var': 'Fuel eval body',
              'bp_var': 'Fuel eval blood pressure', 'symptom_var': 'Fuel eval symptom log',
              'targets_file': str(directory/'targets.json'), 'staples_file': str(directory/'staples.json'),
              'state_dir': str(directory/'state'), 'test_mode': True, 'store_mode': 'local',
              'export_variables': False, 'recalibrate_enabled': False, 'chat_backend': 'estimator',
              'question_backend': 'model', 'model_timeout': '60s', 'log_budget': '90s', 'model': args.model,
              'accounts_enabled': True, 'accounts_root': str(directory/'root'), 'consumer_enabled': True,
              'apple_audience': 'com.logvariables.fuel', 'apple_team_id': 'EVALTEAM01',
              'apple_key_id': 'EVALKEY001', 'apple_private_key': 'env:APPLE_TEST_KEY', 'signup': 'closed',
              'turn_protocol_enabled': True, 'turn_protocol_optimized': True,
              'model_provider': 'codex', 'codex_experimental': True, 'codex_home': str(Path(args.codex_home).resolve()),
              'codex_bin': str(wrapper), 'protocol_debug_all': True, 'protocol_debug_dir': 'on',
              'protocol_effort_text': args.effort, 'protocol_effort_photo': args.effort,
              'codex_rate_calls': 3, 'codex_rate_window': '60s', 'codex_rate_cooldown': '120s',
              'codex_call_timeout': '45s'}
    protected = set(config)-{'model_timeout', 'codex_call_timeout', 'protocol_effort_photo', 'protocol_effort_text'}
    for line in args.extra_config:
        for one in line.splitlines():
            match = re.fullmatch(r'\s*([a-z_0-9]+)\s*=\s*(.+?)\s*', one)
            checks.require(match is not None, 'extra config must contain key = JSON scalar lines')
            key, raw = match.groups()
            checks.require(key not in protected, 'extra config cannot override isolation or manifest field: ' + key)
            checks.require(not re.search(r'token|key|secret|password|root|dir|path|bin|provider|fallback', key), 'unsafe extra config field: ' + key)
            value = json.loads(raw)
            checks.require(isinstance(value, (str, bool, int, float)), 'extra config must be scalar')
            config[key] = value
    text = '# Isolated Fuel L1 test instance. Signup is closed.\n'
    text += ''.join(f'{key} = {json.dumps(value)}\n' for key, value in config.items())
    path = directory/'config.toml'
    validate_configuration(config, directory)
    path.write_text(text)
    path.chmod(0o600)
    return path, config


class Runner:
    def __init__(self, api, clock, inspector, fallbacks, evidence, restart=None, peer=None):
        self.api, self.clock, self.inspector, self.fallbacks = api, clock, inspector, fallbacks
        self.evidence, self.restart, self.peer = evidence, restart, peer
        self.history = {}

    def state(self):
        return snapshot(self.api, self.clock, self.inspector)

    def perform(self, turn, before):
        body = {'client_id': str(uuid.uuid4()), 'local_time': self.clock.local_time()}
        media, method, path = [], 'POST', '/fuel/log'
        if 'send' in turn:
            send = copy.deepcopy(turn['send'])
            media = [('image', x) for x in send.pop('photos', [])]
            if 'audio' in send:
                media.append(('audio', send.pop('audio')))
            body.update(send)
            if 'from' in turn:
                body['proposal_id'] = checks.block(self.history[turn['from']]['entry'], 'goals_proposal')['proposal_id']
        else:
            action = turn['action']
            prior = self.history.get(turn.get('from'), {})
            if action == 'replay':
                method, path, body, media = copy.deepcopy(prior['request'])
            elif action == 'accept_proposal':
                p = checks.block(prior['entry'], 'goals_proposal')
                body = {'client_id': body['client_id'], 'proposal_action': {'proposal_id': p['proposal_id'], 'action': 'accept'}}
            elif action in ('accept_confirm', 'refuse_confirm'):
                p = checks.block(prior['entry'], 'confirm')
                body = {'client_id': body['client_id'], 'confirm': {'pending_id': p['pending_id'], 'accept': action == 'accept_confirm'}}
            elif action == 'button_log':
                candidates = before['buttons']['pinned'] + before['buttons']['suggested']
                checks.require(bool(candidates), 'no button available')
                key = candidates[turn.get('button_index', 0)]['key']
                path = '/fuel/buttons/' + urllib.parse.quote(key, safe='') + '/log'
            elif action == 'revert':
                path = '/fuel/turn/' + checks.block(prior['entry'], 'undo')['turn_id'] + '/revert'
                body.pop('local_time')
            elif action == 'put_goals':
                method, path = 'PUT', '/fuel/goals'
                body = {'base_revision': before['goals']['revision'], 'goals': copy.deepcopy(turn['document'])}
            elif action in ('restart', 'read_state', 'wait_expiry'):
                if action == 'wait_expiry':
                    card = checks.block(prior['entry'], 'goals_proposal')
                    expiry = dt.datetime.fromisoformat(card['expires_at'].replace('Z', '+00:00'))
                    seconds = (expiry-dt.datetime.now(dt.timezone.utc)).total_seconds()
                    if seconds > 60:
                        raise checks.EvidenceError('expiry scenario requires goal_proposal_ttl at most 60s')
                    time.sleep(max(0, seconds)+.1)
                if action == 'restart':
                    checks.require(self.restart is not None, 'restart unavailable')
                    self.restart()
                return 200, {}, ('GET', '/fuel/account', None, [])
            elif action == 'isolation':
                checks.require(self.peer is not None, 'isolation peer unavailable')
                entry_id = (prior['entry'].get('turn_id') or prior['entry'].get('entry_id'))
                code, result = self.peer.transport.request('GET', '/fuel/entry/' + entry_id)
                other_code, other = self.peer.transport.request('GET', '/fuel/entry/nonexistent-entry')
                peer_day = self.peer('GET', '/fuel/day?date=' + self.clock.dates['today'])
                self.action_evidence = {'foreign_status': code, 'foreign_body': result,
                                        'absent_status': other_code, 'absent_body': other, 'peer_day': peer_day}
                return 200, {}, ('GET', '/fuel/entry/[foreign-account]', None, [])
        request = (method, path, body, media)
        self.active_request = request
        status, entry = self.api.transport.request(method, path, body, media)
        self.active_entry = entry
        if status in (200, 202) and (entry.get('turn_id') or entry.get('entry_id')):
            status, entry = self.api.finish(status, entry)
        elif path.endswith('/log') and status in (200, 202):
            raise checks.CheckError('successful log has no turn_id')
        return status, entry, request

    def run(self, scenario, skip_unsupported=False):
        result = {'id': scenario['id'], 'category': scenario['category'], 'needs': scenario.get('needs', []),
                  'scenario_sha256': scenario['_sha256'], 'specification': scenario, 'review': scenario.get('review'), 'turns': [], 'outcome': 'pass'}
        if scenario.get('_fixture_error'):
            result.update(outcome='incomplete', error=scenario['_fixture_error'])
            return result
        if scenario.get('baseline_note'):
            result['baseline_note'] = scenario['baseline_note']
        try:
            result['input_sha256'] = execution_inputs(scenario)
            seed_marker = self.evidence.mark()
            account = self.api('GET', '/fuel/account')
            missing = sorted(set(result['needs'])-set(account['features']))
            result.update(features=account['features'], unsupported=missing)
            if missing and skip_unsupported:
                result['outcome'] = 'incomplete'
                return result
            seed_usage = self.inspector.usage() if hasattr(self.inspector, 'usage') else None
            seeds.seed(scenario['seed'], self.api, self.clock)
            seed_state = self.state()
            seeds.verify(scenario['seed'], seed_state)
            result['seed_calls'] = self.evidence.read(seed_marker)['model_calls']
            checks.require(result['seed_calls'] == 0, 'seeding or account initialization called the model')
            if seed_usage is not None:
                checks.require(seed_usage == seed_state['usage'], 'seeding or welcome charged quota')
                result['seed_usage_before'] = seed_usage
            result['seed_state'] = seed_state
        except (Exception, KeyboardInterrupt) as error:
            if isinstance(error, KeyboardInterrupt):
                result['interrupted'] = True
            result.update(outcome='fail' if isinstance(error, checks.CheckError) and not isinstance(error, checks.EvidenceError) else 'incomplete', failure_stage='seed', error=str(error))
            return result
        for turn in scenario['turns']:
            record = {'id': turn['id'], 'outcome': 'pass', 'cohort': turn.get('cohort', scenario.get('cohort',
                      'photo' if turn.get('send', {}).get('photos') else 'goals' if scenario['category'] in ('goals', 'proposal', 'safety') else 'correction' if scenario['category'] == 'correction' else 'text')),
                      'effort': scenario.get('_effort'), 'expect': turn['expect'], 'natural_language': 'send' in turn,
                      'execution_limits': scenario.get('_execution_limits', {})}
            before = after = None
            finished = None
            self.active_request, self.active_entry = None, {}
            self.action_evidence = {}
            marker = self.evidence.mark()
            started = time.monotonic()
            stage = 'snapshot'
            try:
                before = self.state()
                if turn.get('model_control'):
                    self.evidence.arm(turn['model_control'])
                    observer = threading.Thread(target=self.observe_repair, args=(record,), daemon=True)
                    observer.start()
                stage = 'request'
                started = time.monotonic()
                code, entry, request = self.perform(turn, before)
                finished = time.monotonic()
                record.update(entry=entry, request=request, http_status=code, reply=checks.reply_text(entry),
                              action_evidence=self.action_evidence)
                stage = 'snapshot'
                after = self.state()
                artifacts = self.inspector.artifacts((entry.get('turn_id') or entry.get('entry_id')))
                if not artifacts.get('receipt') and request and request[2] and request[2].get('client_id') and isinstance(self.inspector, Inspector):
                    artifacts = self.inspector.artifacts(client_id=request[2]['client_id'])
                record['artifacts'] = artifacts
                record.update(self.evidence.read(marker))
                record['end_to_end'] = finished-started
                record['latency_without_pacing'] = max(0, record['end_to_end']-record['queue_wait'])
                stage = 'assertion'
                execution = (artifacts.get('receipt') or {}).get('execution')
                record['repair'] = (self.inspector.repair((entry.get('turn_id') or entry.get('entry_id')), execution)
                                    if hasattr(self.inspector, 'repair') else {'verified': False})
                record['repaired'] = record['model_calls'] == 2 and record['repair'].get('attempted', record['repair']['verified'])
                judge_turn(record, turn, before, after, self.fallbacks, seed_state, self.history)
                if record['repaired']:
                    record['outcome'] = 'repaired_pass'
            except (Exception, KeyboardInterrupt) as error:
                if isinstance(error, KeyboardInterrupt):
                    result['interrupted'] = True
                record.update(outcome=(error.verdict if isinstance(error, checks.EvidenceError) else 'incomplete' if stage != 'assertion' or isinstance(error, (KeyError, TypeError, IndexError, KeyboardInterrupt)) else 'fail'), failure_stage=stage, failed_assertion=str(error))
                if 'entry' not in record:
                    record.update(entry=self.active_entry, request=self.active_request, reply=checks.reply_text(self.active_entry))
                record.update(self.evidence.read(marker))
                record['end_to_end'] = (finished or time.monotonic())-started
                record['latency_without_pacing'] = max(0, record['end_to_end']-record['queue_wait'])
                if after is None:
                    try:
                        after = self.state()
                    except Exception as state_error:
                        record['state_error'] = str(state_error)
            if 'artifacts' not in record and record.get('entry'):
                try:
                    record['artifacts'] = self.inspector.artifacts(record['entry'].get('turn_id') or record['entry'].get('entry_id'))
                except Exception as error:
                    record['artifact_error'] = str(error)
            if turn.get('model_control'):
                self.evidence.disarm()
            finalize_repair(record)
            record['state_diff'] = {k: {'before': before.get(k), 'after': after.get(k)} for k in after or {}
                                    if before is not None and before.get(k) != after.get(k)}
            record.update(state_before=before, state_after=after)
            self.history[turn['id']] = record
            result['turns'].append(record)
            if record['outcome'] not in ('pass', 'repaired_pass'):
                expected = expected_failure(record, missing)
                result['outcome'] = 'expected_failure' if expected else record['outcome']
                if expected:
                    record['outcome'] = 'expected_failure'
                for rest in scenario['turns'][len(result['turns']):]:
                    result['turns'].append({'id': rest['id'], 'outcome': 'incomplete', 'failed_assertion': 'earlier turn failed'})
                break
        if result['outcome'] == 'pass' and any(t.get('repaired') for t in result['turns']):
            result['outcome'] = 'repaired_pass'
        if result['outcome'] in ('pass', 'repaired_pass') and scenario.get('review'):
            result['outcome'] = 'needs_review'
        return result

    def observe_repair(self, record):
        deadline = time.monotonic()+90
        while time.monotonic() < deadline and self.evidence.control.exists():
            if self.evidence.repair_wait.exists():
                try:
                    record['pre_repair_state'] = self.state()
                except Exception as error:
                    record['pre_repair_error'] = str(error)
                self.evidence.repair_ack.write_text('observed')
                return
            time.sleep(.02)


def finalize_repair(record):
    receipt = record.get('artifacts', {}).get('receipt') or {}
    ex = receipt.get('execution') or {}
    if 'calls' in ex:
        record['repair'] = execution.repair(ex)
    record['repaired'] = bool(ex.get('repair', {}).get('attempted') or record.get('model_calls', 0) >= 2 or record.get('transport_attempts', 0) >= 2)


class Evidence:
    def __init__(self, directory):
        self.log, self.events = Path(directory)/'instance.log', Path(directory)/'model-starts.jsonl'
        self.control, self.repair_wait, self.repair_ack = [Path(directory)/n for n in ('model-control.json','repair-wait','repair-ack')]

    def arm(self, control):
        self.disarm()
        control = dict(control, seen=0)
        if control['mode'] == 'canned':
            path = (REPO/control['answer']).resolve()
            checks.require(path.is_file(), 'model control fixture missing')
            control['answer'] = str(path)
        write_json(self.control, control)

    def disarm(self):
        for path in (self.control, self.repair_wait, self.repair_ack):
            path.unlink(missing_ok=True)

    def mark(self):
        return tuple(len(p.read_text()) if p.exists() else 0 for p in (self.log, self.events))

    def read(self, mark):
        deadline = time.monotonic()+2
        while True:
            result = call_evidence(self.log, self.events, *mark)
            if result['transport_attempts'] >= result['model_calls'] or time.monotonic() >= deadline:
                return result
            time.sleep(.05)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--fueld')
    parser.add_argument('--rejudge', metavar='RUN_DIR', help='judge stored evidence offline without starting a server')
    parser.add_argument('--scenario-dir', default=str(HERE/'scenarios'))
    parser.add_argument('--scenarios', nargs='+', help='ids, separated by spaces or commas')
    parser.add_argument('--run-dir')
    parser.add_argument('--port', type=int, default=8896)
    parser.add_argument('--codex-home', default='/home/johannes/.codex-olli')
    parser.add_argument('--codex-bin', default='/home/johannes/.local/bin/codex')
    parser.add_argument('--model', default='gpt-6-astra')
    parser.add_argument('--effort', choices=['low', 'medium', 'high'], default='low')
    parser.add_argument('--pace', type=float, default=20)
    parser.add_argument('--lease', default='/home/johannes/work/swarm/tmp/fuel-model-lease.json')
    parser.add_argument('--extra-config', action='append', default=[])
    parser.add_argument('--baseline')
    parser.add_argument('--skip-unsupported', action='store_true')
    args = parser.parse_args(argv)
    os.umask(0o077)
    if args.rejudge:
        from rejudge import rejudge
        result = rejudge(args.rejudge, args.scenario_dir, args.baseline)
        print(json.dumps(result['summary']['categories'], indent=2))
        return 0 if result['summary']['gate']['required_pass'] else 1
    checks.require(args.fueld and args.run_dir, '--fueld and --run-dir are required for a live run')
    directory = Path(args.run_dir).resolve()
    checks.require(HERE in directory.parents, 'run-dir must be a new directory under eval/unified/')
    checks.require(1024 <= args.port <= 65535 and args.port != 8796, 'invalid or production port')
    selected = [x for group in args.scenarios or [] for x in group.split(',')]
    scenarios = load_scenarios(args.scenario_dir, selected)
    fallbacks = load_fallbacks()
    fixtures = json.loads((HERE/'fixtures.json').read_text())['media']
    for scenario in scenarios:
        try:
            for turn in scenario['turns']:
                send = turn.get('send', {})
                media = send.get('photos', []) + ([send['audio']] if send.get('audio') else [])
                for fixture in media:
                    checks.require(fixture in fixtures, 'unknown fixture ' + fixture)
                    checks.require(digest(fixtures[fixture]['path']) == fixtures[fixture]['sha256'], 'fixture checksum mismatch: ' + fixture)
        except (OSError, checks.CheckError) as error:
            scenario['_fixture_error'] = str(error)
    binary = Path(args.fueld).resolve()
    binary_hash = digest(binary)
    directory.mkdir(mode=0o700, parents=True, exist_ok=False)
    for name in ('state', 'root', 'tmp', 'home'):
        (directory/name).mkdir(mode=0o700)
    (directory/'TEST_INSTANCE').write_text('Fuel unified L1. Disposable accounts.\n')
    redactor = Redactor()
    instance = None
    report = {'version': 1, 'started_at': dt.datetime.now(dt.timezone.utc).isoformat(),
              'manifest': {'binary': str(binary), 'binary_sha256': binary_hash, 'model': args.model,
                           'effort': args.effort, 'fixtures': fixtures,
                           'full_inventory_selected': {s['id'] for s in scenarios} == set(json.loads((HERE/'inventory.json').read_text())['implemented']),
                           'data_sha256': {str(p.relative_to(HERE)): digest(p) for p in (HERE/'fixtures').glob('*.json')},
                           'fixture_metadata': json.loads((HERE/'fixtures.json').read_text())['notes'],
                           'suite_sha256': {str(p.relative_to(HERE)): digest(p) for p in HERE.glob('*.py')}},
              'scenarios': []}
    exit_code = 2
    try:
        config_path, config = configuration(args, directory)
        report['manifest'].update(config=config, config_sha256=digest(config_path),
                                  codex_binary_sha256=digest(args.codex_bin), fallbacks=fallbacks)
        env = {'PATH': os.environ.get('PATH', '/usr/bin:/bin'), 'HOME': str(directory/'home')}
        legacy = uuid.uuid4().hex + uuid.uuid4().hex
        redactor.add(legacy)
        apple = Path('/home/johannes/work/fuel-gemini-eval/inst/apple-test-key.pem').read_text()
        redactor.add(apple)
        for line in apple.splitlines():
            redactor.add(line)
        env.update(FUEL_LEGACY_TOKEN=legacy, APPLE_TEST_KEY=apple, MODEL_KEY='unused', TMPDIR=str(directory/'tmp'))
        instance = Instance(binary, config_path, directory, env, redactor)
        atexit.register(instance.stop)
        accounts = [instance.create_account() for _ in scenarios]
        peer_account = instance.create_account() if any(s['id'] == 'account-isolation' for s in scenarios) else None
        peer = API(Transport(f'http://127.0.0.1:{args.port}', peer_account['token'], fixtures)) if peer_account else None
        apis = [API(Transport(f'http://127.0.0.1:{args.port}', account['token'], fixtures)) for account in accounts]
        instance.expected_account = accounts[0]['account_id']
        instance.start(apis[0])
        for index, (scenario, account, api) in enumerate(zip(scenarios, accounts, apis, strict=True)):
            scenario['_effort'] = args.effort
            active_config = scenario_configuration(config, scenario, directory)
            scenario['_execution_limits'] = execution.configured_limits(active_config)
            scenario['_effective_config'] = active_config
            def restart():
                instance.stop()
                instance.start(apis[0])
            runner = Runner(api, ScenarioClock(scenario['utc_offset']), Inspector(directory/'root', account['account_id']),
                            fallbacks, Evidence(directory), restart, peer)
            if scenario.get('requires_config') or (index and scenarios[index-1].get('requires_config')):
                instance.stop()
                config_path.write_text(''.join(f'{k} = {json.dumps(v)}\n' for k,v in active_config.items()))
                instance.start(apis[0])
            result = runner.run(scenario, args.skip_unsupported)
            report['scenarios'].append(redactor.clean(result))
            print(scenario['id'] + ': ' + result['outcome'], flush=True)
            from report import write_reports
            write_reports(directory, redactor.clean(report), args.baseline)
            if result.get('interrupted'):
                raise KeyboardInterrupt('interrupted; partial turn evidence retained')
        exit_code = 0 if all(s['outcome'] in ('pass', 'repaired_pass') for s in report['scenarios']) else 1
    except (Exception, KeyboardInterrupt) as error:
        report['fatal_error'] = redactor.text(str(error) or type(error).__name__)
    finally:
        if instance:
            instance.stop()
        report['all_call_evidence'] = Evidence(directory).read((0, 0))
        report['finished_at'] = dt.datetime.now(dt.timezone.utc).isoformat()
        from report import write_reports
        final_report = redactor.clean(report)
        write_reports(directory, final_report, args.baseline)
        report['summary'] = final_report['summary']
    return 0 if exit_code != 2 and report['summary']['gate']['required_pass'] else (2 if exit_code == 2 else 1)


if __name__ == '__main__':
    def interrupted(signum, frame):
        raise KeyboardInterrupt('interrupted by signal ' + str(signum))
    signal.signal(signal.SIGTERM, interrupted)
    try:
        sys.exit(main())
    except Exception as error:
        print(type(error).__name__ + ': ' + str(error), file=sys.stderr)
        sys.exit(2)
