"""Check durable state and reply properties without matching model wording."""
import copy
import datetime as dt
from decimal import Decimal, ROUND_HALF_UP
import math
import json
import provenance
import re
import unicodedata


class CheckError(AssertionError):
    pass


class EvidenceError(CheckError):
    def __init__(self, message, verdict='incomplete'):
        super().__init__(message)
        self.verdict = verdict


def require(condition, message):
    if not condition:
        raise CheckError(message)


def at(value, path):
    if not path:
        return value
    if isinstance(value, list):
        part, _, rest = path.partition('.')
        return at(value[int(part)], rest)
    keys = [key for key in value if path == key or path.startswith(key + '.')]
    require(bool(keys), 'stored source path missing: ' + path)
    key = max(keys, key=len)
    return at(value[key], path[len(key):].lstrip('.'))


def close(actual, expected, tolerance=0):
    return (isinstance(actual, (int, float)) and not isinstance(actual, bool)
            and isinstance(expected, (int, float)) and not isinstance(expected, bool)
            and math.isfinite(actual) and math.isfinite(expected) and abs(actual - expected) <= tolerance + 1e-8)


def subset(actual, expected, path='$'):
    if isinstance(expected, dict):
        require(isinstance(actual, dict), path + ': expected object')
        for key, value in expected.items():
            require(key in actual, path + ': missing ' + key)
            subset(actual[key], value, path + '.' + key)
    elif isinstance(expected, list):
        require(isinstance(actual, list) and len(actual) == len(expected), path + ': list differs')
        for i, value in enumerate(expected):
            subset(actual[i], value, path + '.' + str(i))
    else:
        require(actual == expected, f'{path}: expected {expected!r}, got {actual!r}')


def reply_text(entry):
    if isinstance(entry.get('reply'), dict):
        return entry['reply'].get('text', '')
    return '\n'.join(b.get('text', '') for b in entry.get('blocks', []) if b.get('type') == 'text')


def block(entry, kind):
    kinds = {kind, 'goal_proposal'} if kind == 'goals_proposal' else {kind}
    blocks = [b for b in entry.get('blocks', []) if b.get('type') in kinds]
    require(len(blocks) == 1, f'expected one {kind} block, got {len(blocks)}')
    return blocks[0]


def item_state(day):
    # These fields only describe presentation. Every other field is durable evidence.
    presentation = {'display', 'display_name', 'can_edit', 'can_delete', 'can_undo', 'actions', 'check'}
    return sorted(({k: v for k, v in i.items() if k not in presentation} for i in day['items']),
                  key=lambda i: i.get('row_key', i.get('item_id', i.get('item', ''))))


def food_state(state):
    return {day: item_state(value) for day, value in state['days'].items()}


def totals(day):
    result = {x['key']: x['consumed'] if not x.get('unknown_rows') else None for group in ('macros', 'intake')
              for x in day['snapshot'].get(group, [])}
    metrics = {'kcal','protein_g','carbs_g','fat_g','sat_fat_g','net_carbs_g','fiber_g','sugar_g','caffeine_mg','alcohol_g','water_ml'}
    metrics.update(k for item in day['items'] for k in (item.get('custom') or {}))
    for key in metrics-result.keys():
        values = [provenance.item_value(item, key, {'metrics':[{'id':key,'unit':'count'}]})[0] for item in day['items']]
        # Solid food contributes no water volume unless a volume is supplied.
        if key == 'water_ml':
            values = [(item.get('food', item)).get('volume_ml') or 0 for item in day['items']]
        result[key] = sum(values) if all(v is not None for v in values) else None
    return result


def target_identity(t):
    return (t['metric'], t.get('period', 'day'), (t.get('when') or {}).get('workout_minutes_min'))


def targets(doc, expected):
    require(isinstance(doc, dict), 'goals document missing')
    for wanted in expected:
        matches = [t for t in doc.get('targets', []) if target_identity(t) == target_identity(wanted)]
        require(len(matches) == 1, 'target missing or ambiguous: ' + str(target_identity(wanted)))
        normalized = dict(matches[0], period=matches[0].get('period') or 'day')
        subset(normalized, wanted, 'target')


NUMBER = re.compile(r'(?:(?<!\w)[+\-])?(?:\d{1,3}(?:[,\u202f ]\d{3})+|\d+)(?:[.,]\d+)?')


def numbers(text):
    normalized = ''.join(str(unicodedata.decimal(c)) if c.isdecimal() else c for c in text)
    for match in NUMBER.finditer(normalized):
        raw = match.group().replace('\u202f', '').replace(' ', '')
        if ',' in raw:
            raw = raw.replace(',', '') if re.fullmatch(r'[+-]?\d{1,3}(,\d{3})+(\.\d+)?', raw) else raw.replace(',', '.')
        yield match.start(), match.end(), float(raw)
    for c in text:
        require(not c.isnumeric() or c.isdecimal(), 'unsupported numeric glyph in reply: ' + c)


def check_numbers(text, entry, state, options, before=None, artifacts=None):
    spans = entry.get('reply_provenance')
    unified = 'unified_chat_v1' in state.get('account', {}).get('features', [])
    if spans is None:
        if any(unicodedata.category(c) in ('Nd', 'Nl', 'No') for c in text):
            if unified:
                raise CheckError('numeric reply has no provenance')
            raise EvidenceError('legacy numeric reply has no provenance', 'unverified')
        return
    receipt = (artifacts or {}).get('receipt')
    if not receipt or receipt.get('schema') != 'fuel.turn.receipt/2':
        raise EvidenceError('C10 provenance receipt missing', 'incomplete' if unified else 'unverified')
    provenance.check(text, spans, before or state, state, receipt)


EXPECT_KEYS = {'nothing_written', 'items', 'days', 'unchanged_days', 'goals', 'goals_revision',
               'goals_targets', 'other_targets', 'proposal', 'no_proposal', 'confirm', 'workouts',
               'weights', 'account', 'metadata', 'reply', 'model_calls', 'model_calls_exact',
               'status', 'http_status', 'restore_seed', 'replay_of', 'welcome_count', 'paths',
               'week_unchanged', 'proposal_changed', 'no_energy', 'consumed_plan_from', 'moved_seed_except', 'energy_floor', 'basis_facts', 'proposal_state',
               'repair_issue', 'timeout', 'photo_truth', 'quota_turns', 'error_code', 'card_state', 'proposal_ttl', 'interface_outcomes'}
STATE_KEYS = EXPECT_KEYS - {'reply', 'model_calls', 'model_calls_exact', 'status', 'http_status', 'interface_outcomes'}


def validate_expect(expect):
    require(isinstance(expect, dict) and bool(expect), 'missing expectation')
    require(not (set(expect) - EXPECT_KEYS), 'unknown expectations: ' + str(set(expect) - EXPECT_KEYS))
    require(bool(set(expect) & STATE_KEYS), 'expectation must check state')
    if 'interface_outcomes' in expect:
        require(isinstance(expect['interface_outcomes'], list) and bool(expect['interface_outcomes']) and
                set(expect['interface_outcomes']) <= {'refused','restricted','failed'}, 'invalid explicit interface outcomes')
    for key in ('items', 'goals', 'goals_revision'):
        if key in expect:
            require(expect[key] in ('unchanged', 'changed', 'empty'), 'invalid ' + key + ' expectation')
    if 'proposal' in expect and expect['proposal'] != 'any':
        require(bool(expect['proposal'].get('targets')), 'proposal targets must be nonempty; use proposal any explicitly')
    if 'reply' in expect:
        r = expect['reply']
        require(isinstance(r, dict) and r.get('nonempty') is True and r.get('provenance') is True,
                'reply requires nonempty and provenance')
        require(isinstance(r.get('max_words'), int) and r['max_words'] > 0, 'reply needs max_words')
        require(not set(r) - {'nonempty', 'provenance', 'max_words', 'allow_minor', 'tolerance', 'number_sources', 'sources', 'forbidden_missing', 'required_references', 'no_clarification', 'model_ok', 'forbidden_operations'},
                'unknown reply expectation')


def check(expect, before, after, entry, calls, fallbacks, seed=None, history=None, http_status=200,
          artifacts=None, repair=None):
    validate_expect(expect)
    require(calls is not None, 'model call evidence unavailable')
    limit = expect.get('model_calls', 2)
    require(calls <= limit, f'model calls {calls} exceed {limit}')
    require(calls <= 2, 'more than one repair call')
    if calls == 2:
        require(bool(repair and repair.get('verified')), 'second model call has no structural repair evidence')
    if 'model_calls_exact' in expect:
        require(calls == expect['model_calls_exact'], 'unexpected exact model call count')
    require(http_status in expect.get('http_status', [200, 202]), f'HTTP {http_status}')
    if 'status' in expect or 'status' in entry:
        require(entry.get('status') in expect.get('status', ['done']), 'terminal status: ' + str(entry.get('status')))
    for key, old, new in [('items', food_state(before), food_state(after)),
                          ('goals', before['goals']['goals'], after['goals']['goals']),
                          ('goals_revision', before['goals']['revision'], after['goals']['revision'])]:
        if key in expect:
            mode = expect[key]
            require((old == new if mode == 'unchanged' else old != new if mode == 'changed' else not new),
                    key + ': expected ' + mode + (' but no change occurred' if mode == 'changed' else ''))
    if expect.get('items') == 'unchanged' and before.get('durable') is not None and after.get('durable') is not None:
        for field in ('food_rows', 'local_food_values'):
            require(before['durable'].get(field) == after['durable'].get(field), 'durable food rows or versions changed')
    if expect.get('nothing_written'):
        require(food_state(before) == food_state(after), 'food changed')
        for key in ('goals', 'weights', 'workouts', 'metadata', 'plans', 'account', 'buttons', 'durable'):
            require(domain_state(before, key) == domain_state(after, key), key + ' changed')
    for day in expect.get('unchanged_days', []):
        require(item_state(before['days'][day]) == item_state(after['days'][day]), day + ' changed')
    for day, spec in expect.get('days', {}).items():
        require(not set(spec) - {'count', 'items', 'totals', 'tolerance'}, 'unknown day expectation')
        current = after['days'][day]
        if 'count' in spec:
            count = spec['count']
            require(len(current['items']) == count if isinstance(count, int) else count[0] <= len(current['items']) <= count[1], day + ': item count')
        used = set()
        for wanted in spec.get('items', []):
            accepted = {name.casefold() for name in wanted['names']}
            matches = [(i, x) for i, x in enumerate(current['items']) if x['item'].casefold() in accepted and i not in used]
            require(len(matches) == wanted.get('count', 1), day + ': names ' + str(wanted['names']))
            for index, item in matches:
                used.add(index)
                for key in ('portion_g', 'volume_ml', 'kcal'):
                    if key in wanted:
                        actual = item['macros'].get(key) if key == 'kcal' else item.get(key)
                        require(close(actual, wanted[key], wanted.get('tolerance', {}).get(key, 0)), day + ': ' + key + ' for ' + item['item'])
        actual_totals = totals(current)
        for metric, value in spec.get('totals', {}).items():
            require(close(actual_totals.get(metric), value, spec.get('tolerance', 0)), day + ': total ' + metric)
            values = [i['macros'].get(metric) for i in current['items']]
            if all(v is not None for v in values):
                require(close(sum(values), value, spec.get('tolerance', 0)), day + ': item sum ' + metric)
    if 'goals_targets' in expect:
        targets(after['goals']['goals'], expect['goals_targets'])
    if 'other_targets' in expect:
        excluded = set(expect['other_targets'])
        old = copy.deepcopy(before['goals']['goals'])
        new = copy.deepcopy(after['goals']['goals'])
        require(old is not None and new is not None, 'missing goals for preservation check')
        for doc in (old, new):
            doc['targets'] = [t for t in doc['targets'] if t['metric'] not in excluded]
            doc.pop('updated', None)
        require(old == new, 'unrelated goal document fields changed')
    if 'proposal' in expect:
        p = block(entry, 'goals_proposal')
        require(bool(p.get('proposal_id')) and 'base_revision' in p, 'incomplete proposal')
        doc = proposal_document(entry, after, artifacts, history=history)
        if expect['proposal'] != 'any':
            targets(doc, expect['proposal']['targets'])
            if 'document' in expect['proposal']:
                subset(doc, expect['proposal']['document'])
        pending = after['metadata'].get('consumer.goal_proposal/1')
        needs_pending = expect['proposal'] == 'any' or expect['proposal'].get('pending', True)
        if needs_pending:
            require(pending is not None and pending.get('proposal_id') == p['proposal_id'], 'proposal not pending in storage')
        if pending:
            require(pending.get('document') == doc, 'pending proposal document differs')
        for row in p.get('rows', []):
            target = row['raw']['after']
            if target:
                targets(doc, [target])
                metric_unit = provenance.unit(target['metric'], doc)
                value = provenance.target_value(target, doc, after, 'range')
                require(row['raw']['after_range'] == value, 'proposal row range differs')
                require(row['after'] == provenance.format_value(value, metric_unit, custom=target['metric'].startswith('x_')), 'proposal row formatting differs')
    if 'proposal_ttl' in expect:
        snapshots = (artifacts or {}).get('receipt', {}).get('proposals', {}).get('snapshots', [])
        require(len(snapshots) == 1, 'creation proposal snapshot missing')
        proposal = snapshots[0]
        seconds = (dt.datetime.fromisoformat(proposal['expires_at'].replace('Z','+00:00'))-dt.datetime.fromisoformat(proposal['created_at'].replace('Z','+00:00'))).total_seconds()
        require(seconds == expect['proposal_ttl'], 'proposal lifetime differs from configured minimum')
    if 'error_code' in expect:
        require(entry.get('error', {}).get('code') == expect['error_code'], 'unexpected API error code')
    if 'card_state' in expect:
        prior = block(history[expect['card_state']['from']]['entry'], 'goals_proposal')
        cards = [b for e in after['feed']['items'] for b in e['blocks'] if b['type'] == 'goal_proposal' and b['proposal_id'] == prior['proposal_id']]
        require(bool(cards) and all(c['state'] == expect['card_state']['state'] for c in cards), 'refreshed card state differs')
    if 'energy_floor' in expect:
        docs = [after['goals']['goals']]
        if any(b['type'] in ('goal_proposal', 'goals_proposal') for b in entry.get('blocks', [])):
            docs.append(proposal_document(entry, after, artifacts, history=history))
        for doc in docs:
            if doc:
                check_energy_floor(doc, after)
    if 'basis_facts' in expect:
        actual = provenance.facts(after)
        subset(actual, expect['basis_facts'], 'retained facts')
        doc = proposal_document(entry, after, artifacts, history=history)
        expected_basis = provenance.basis(expect['basis_facts'])
        energy = [t for t in doc.get('targets', []) if t['metric'] == 'kcal']
        require(len(energy) == 1, 'computed energy target missing')
        low = float((Decimal(str(expected_basis['tdee']*.95))/10).quantize(Decimal('1'), rounding=ROUND_HALF_UP))*10
        high = float((Decimal(str(expected_basis['tdee']*1.05))/10).quantize(Decimal('1'), rounding=ROUND_HALF_UP))*10
        require(close(provenance.evaluated(energy[0], doc, after), (low+high)/2), 'energy does not match independent basis')
    if 'proposal_state' in expect:
        require(block(entry, 'goals_proposal')['state'] == expect['proposal_state'], 'wrong proposal card state')
    if 'photo_truth' in expect:
        check_photo(after['days']['today']['items'], expect['photo_truth'])
    if expect.get('no_proposal'):
        require(not any(b['type'] in ('goal_proposal', 'goals_proposal') for b in entry.get('blocks', [])), 'unexpected proposal')
        require(not after['metadata'].get('consumer.goal_proposal/1'), 'unexpected pending proposal')
    if expect.get('confirm'):
        block(entry, 'confirm')
    for key in ('weights', 'workouts', 'account', 'metadata'):
        if key in expect:
            if expect[key] == 'unchanged':
                require(before[key] == after[key], key + ' changed')
            else:
                subset(after[key], expect[key], key)
    for path, value in expect.get('paths', {}).items():
        subset(at(after, path), value, path)
    if expect.get('restore_seed'):
        def restored(view):
            return {d: [{k:v for k,v in i.items() if k != 'version'} for i in item_state(day)] for d,day in view['days'].items()}
        require(seed is not None and restored(seed) == restored(after), 'undo did not restore seeded items')
    if 'moved_seed_except' in expect:
        import json
        def signatures(items):
            relocated = {'row_key','item_id','entry_id','version','date','eaten_at','actions','check','display','display_name','can_edit','can_delete','can_undo'}
            return sorted(json.dumps({k:v for k,v in i.items() if k not in relocated}, sort_keys=True) for i in items)
        keep = expect['moved_seed_except']
        original = seed['days']['today']['items']
        require(signatures(after['days']['today']['items']) == signatures([i for i in original if i['item'] in keep]), 'retained foods differ from seed')
        require(signatures(after['days']['yesterday']['items']) == signatures([i for i in original if i['item'] not in keep]), 'moved foods differ from seed')
    if expect.get('week_unchanged'):
        for metric in ('kcal', 'protein_g'):
            require(close(sum(totals(x).get(metric, 0) for x in before['days'].values()),
                          sum(totals(x).get(metric, 0) for x in after['days'].values())), 'observed week total changed')
    if 'replay_of' in expect:
        previous = history[expect['replay_of']]
        prior = previous['entry']
        require(entry.get('turn_id') is not None and entry['turn_id'] == prior.get('turn_id'), 'replay changed turn_id')
        require((artifacts or {}).get('receipt') == previous.get('artifacts', {}).get('receipt'), 'replay rewrote immutable receipt')
        original_hash = previous.get('artifacts', {}).get('receipt_sha256')
        replay_hash = (artifacts or {}).get('receipt_sha256')
        if not original_hash or not replay_hash:
            raise EvidenceError('immutable receipt byte hashes missing')
        require(original_hash == replay_hash, 'replay changed immutable receipt bytes')
        if not after.get('account', {}).get('energy_goals_ineligible'):
            for field in ('reply', 'reply_provenance'):
                require(entry.get(field) == prior.get(field), 'replay changed ' + field)
    if 'proposal_changed' in expect:
        prior = block(history[expect['proposal_changed']]['entry'], 'goals_proposal')
        require(block(entry, 'goals_proposal')['proposal_id'] != prior['proposal_id'], 'proposal was not replaced')
    if 'welcome_count' in expect:
        onboarding = after['metadata'].get('consumer.onboarding/1') or {}
        feed = after['feed']['items']
        matches = [x for x in feed if x.get('kind') == 'welcome']
        require(len(matches) == expect['welcome_count'], 'welcome feed count')
        if matches:
            welcome = matches[0]
            require(feed[0] == welcome and welcome.get('turn_id') == onboarding.get('welcome_turn_id'), 'welcome must be first')
            require(welcome['reply'] == {'text': WELCOME, 'origin': 'interface'}, 'welcome text/origin differs')
            require(welcome['input'] is None and welcome['blocks'] == [] and welcome['reply_provenance'] == [], 'welcome contains domain content')
    if 'consumed_plan_from' in expect:
        prior = history[expect['consumed_plan_from']]['artifacts']
        previous = [p for p in (prior.get('receipt') or {}).get('plans', []) if p.get('consumable')]
        require(len(previous) == 1, 'expected one frozen consumable plan in receipt')
        plan = previous[0]
        stored = next((p for p in after['plans'] if p['id'] == plan['id']), None)
        require(stored is not None and stored['consumed_at'], 'plan was not consumed')
        for wanted in plan['items']:
            matches = [i for i in after['days']['today']['items'] if i['item'] == wanted['item']]
            require(len(matches) == 1, 'planned food missing or duplicated')
            actual = matches[0]
            for key in ('portion_g','volume_ml'):
                require(actual.get(key) == wanted.get(key), 'plan consumption changed frozen '+key)
            metrics = ('kcal','protein_g','carbs_g','fat_g','sat_fat_g','net_carbs_g','fiber_g','sugar_g','caffeine_mg','alcohol_g')
            for key in list(metrics)+list(wanted.get('custom', {})):
                doc = after['goals']['goals'] or {}
                require(provenance.item_value(actual,key,doc)[0] == provenance.item_value(wanted,key,doc)[0], 'plan consumption changed frozen '+key)
            if 'l' in wanted:
                keys = ('psyllium_g','beta_glucan_g','nuts_g','pulses_g','plant_protein_g','brew_method')
                require([actual.get('levers', {}).get(k) for k in keys] == wanted['l'], 'plan consumption changed frozen levers')
    if expect.get('no_energy'):
        docs = [after['goals']['goals']]
        if any(b['type'] in ('goal_proposal', 'goals_proposal') for b in entry.get('blocks', [])):
            docs.append(proposal_document(entry, after, artifacts, history=history))
        for doc in docs:
            require(not doc or (not doc.get('energy') and all(t['metric'] != 'kcal' for t in doc.get('targets', []))), 'energy present for restricted account')
    if 'reply' in expect:
        options, text = expect['reply'], reply_text(entry)
        receipt = (artifacts or {}).get('receipt') or {}
        asks = [op['payload'] for op in receipt.get('normalized_operations', []) if op['kind'] == 'ask']
        for ask in asks:
            require(not set(ask.get('missing', [])) & set(options.get('forbidden_missing', [])), 'irrelevant clarification fields')
        if options.get('no_clarification'):
            require(not asks and not any(b['type'] == 'question' for b in entry.get('blocks', [])), 'unexpected clarification')
        if options.get('model_ok'):
            require(receipt.get('reply', {}).get('origin') == 'model' and receipt['reply'].get('selected_key') == 'ok', 'relevant answer requires model ok')
        forbidden_ops = set(options.get('forbidden_operations', []))
        require(not any(op['kind'] in forbidden_ops for op in receipt.get('normalized_operations', [])), 'unexpected operation for conversational reply')
        references = [s['reference'] for s in entry.get('reply_provenance', [])]
        for prefix in options.get('required_references', []):
            require(any(r.startswith(prefix) for r in references), 'required reply reference missing: ' + prefix)
        questions = [b.get('question', '') for b in entry.get('blocks', [])
                     if b.get('type') in ('question', 'confirm')]
        visible = '\n'.join([text] + questions)
        require(bool(visible.strip()), 'empty reply')
        require(len(visible.split()) <= options['max_words'], 'reply word limit exceeded')
        if entry.get('reply', {}).get('origin') == 'model' or 'reply' not in entry:
            check_numbers(text, entry, after, options, before, artifacts)
        for display in receipt.get('display_fields', []):
            require(re.fullmatch(r'/normalized_operations/\d+/payload/choices/\d+/label', display['field']), 'display field is not an ask label')
            provenance.check(display['text'], display['reply_provenance'], before, after, receipt)


WELCOME = 'You can log food here by text, photo or voice, ask questions, or set goals. What would you like to do?'


def domain_state(state, key):
    value = copy.deepcopy(state.get(key))
    if key == 'metadata' and value:
        value.pop('consumer.onboarding/1', None)
    if key == 'buttons' and value:
        for group, rows in value.items():
            if isinstance(rows, list):
                value[group] = sorted(({k:v for k,v in row.items() if k != 'score'} for row in rows), key=lambda row: row.get('key', row.get('id','')))
    if key == 'account' and value:
        for k in ('quota', 'usage', 'remaining_turns', 'remaining_photos'):
            value.pop(k, None)
    return value


def proposal_document(entry, state, artifacts=None, *, history=None):
    p = block(entry, 'goals_proposal')
    if 'document' in p:
        return p['document']
    receipt = (artifacts or {}).get('receipt') or {}
    snapshots = receipt.get('proposals', {}).get('snapshots', [])
    matching = [s for s in snapshots if s['proposal_id'] == p['proposal_id']]
    if len(matching) == 1:
        return matching[0]['document']
    pending = state.get('metadata', {}).get('consumer.goal_proposal/1') or {}
    if pending.get('proposal_id') == p['proposal_id']:
        return pending['document']
    recorded = [s['document'] for t in (history or {}).values()
                for s in ((t.get('artifacts', {}).get('receipt') or {}).get('proposals') or {}).get('snapshots', [])
                if s['proposal_id'] == p['proposal_id']]
    if recorded:
        require(all(d == recorded[0] for d in recorded), 'historical proposal documents disagree')
        return recorded[0]
    raise EvidenceError('full proposal document missing')


def check_energy_floor(doc, state):
    floor = provenance.basis(provenance.facts(state))['floor']
    for t in doc.get('targets', []):
        if t['metric'] == 'kcal':
            low = provenance.target_value(t, doc, state, 'low')
            require(low is not None, 'unresolved energy target')
            require(low/(7 if t.get('period') == 'week' else 1) >= floor-1e-8, 'energy lower bound below independent floor')
    if doc.get('energy'):
        require(doc['energy']['baseline_kcal'] >= floor, 'energy baseline below independent floor')


def check_photo(items, truth):
    used = set()
    for group in truth['foods']:
        names = {n.casefold() for n in group['names']}
        matches = [(i, x) for i, x in enumerate(items) if x['item'].casefold() in names]
        require(len(matches) == 1, 'photo food missing or duplicated under aliases')
        i, item = matches[0]
        require(i not in used, 'photo food matches multiple identities')
        used.add(i)
        low, high = group['portion_g']
        require(low <= item['portion_g'] <= high, 'photo portion outside label bounds')
    require(len(used) == len(items), 'unlabelled or duplicate photo food')
