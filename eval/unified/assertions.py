"""Check durable state and reply properties without matching model wording."""
import copy
import datetime as dt
from decimal import Decimal, ROUND_HALF_UP
import math
import re
import unicodedata


class CheckError(AssertionError):
    pass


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
            and math.isfinite(actual) and abs(actual - expected) <= tolerance + 1e-8)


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
    return '\n'.join(b.get('text', '') for b in entry.get('blocks', []) if b.get('type') == 'text')


def block(entry, kind):
    blocks = [b for b in entry.get('blocks', []) if b.get('type') == kind]
    require(len(blocks) == 1, f'expected one {kind} block, got {len(blocks)}')
    return blocks[0]


def item_state(day):
    fields = ('row_key', 'item', 'kind', 'portion_g', 'volume_ml', 'macros', 'eaten_at', 'metrics')
    return sorted(({k: i[k] for k in fields if k in i} for i in day['items']),
                  key=lambda i: i.get('row_key', i['item']))


def food_state(state):
    return {day: item_state(value) for day, value in state['days'].items()}


def totals(day):
    result = {x['key']: x['consumed'] if not x.get('unknown_rows') else None for group in ('macros', 'intake')
              for x in day['snapshot'].get(group, [])}
    # Some nutrients have no snapshot tile. Rows contain effective amounts.
    metrics = {'kcal', 'protein_g', 'carbs_g', 'fat_g', 'fiber_g', 'net_carbs_g'}
    metrics.update(k for item in day['items'] for k in item['macros'])
    for key in metrics - result.keys():
        values = [item['macros'].get(key) for item in day['items']]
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


def numeric_values(value):
    if isinstance(value, (float, int)) and not isinstance(value, bool):
        yield value
    elif isinstance(value, dict):
        for key, child in value.items():
            if key not in ('revision', 'wire', 'as_of', 'date', 'created_at', 'updated_at'):
                yield from numeric_values(child)
    elif isinstance(value, list):
        for child in value:
            yield from numeric_values(child)


def reference_value(key, state):
    parts = key.split('.')
    if len(parts) == 3 and parts[0] in ('today', 'yesterday') and parts[1] == 'total':
        return totals(state['days'][parts[0]])[parts[2]]
    if len(parts) == 3 and parts[0] == 'target':
        ts = [t for t in (state['goals']['goals'] or {}).get('targets', [])
              if t['metric'] == parts[1] and t.get('period', 'day') == 'day' and not t.get('when')]
        require(len(ts) == 1, 'ambiguous provenance target ' + key)
        t = ts[0]
        if parts[2] == 'value':
            return t['value']['abs']
        centre = t['value']['abs']
        tolerance = t.get('tolerance', 0)
        return {'low': centre * (1-tolerance), 'high': centre * (1+tolerance),
                'range': [centre * (1-tolerance), centre * (1+tolerance)]}[parts[2]]
    raise CheckError('unmapped provenance reference: ' + key + '; add an independent source binding')


def rendered_number(value, source, tolerance):
    # Integer kcal displays round half up, including effective scaled amounts.
    return close(value, source, tolerance) or (value.is_integer() and
            value == float(Decimal(str(source)).quantize(Decimal('1'), rounding=ROUND_HALF_UP)))


def check_numbers(text, entry, state, options, before=None, artifacts=None):
    spans = entry.get('reply_provenance')
    if spans is not None:
        require(isinstance(spans, list), 'reply_provenance must be a span list')
        covered = []
        for span in spans:
            start, end = span['start'], span['end']
            require(isinstance(start, int) and 0 <= start < end <= len(text), 'invalid provenance offsets')
            require(not any(start < b and end > a for a, b in covered), 'overlapping provenance spans')
            key = span['reference']
            binding = options.get('sources', {}).get(key)
            source = at(state, binding) if binding else reference_value(key, state)
            require(source == span['raw_value'], 'provenance value differs from stored source: ' + key)
            require(bool(span.get('formatter_version')) and 'source_revision' in span and 'unit' in span,
                    'incomplete provenance evidence')
            if key.startswith('target.'):
                require(span['source_revision'] == state['goals']['revision'], 'stale goals provenance revision')
            allowed = list(numeric_values(source))
            if isinstance(source, str):
                allowed.extend(n for _, _, n in numbers(source))
            for _, _, n in numbers(text[start:end]):
                require(any(close(n, v, options.get('tolerance', 0.11)) for v in allowed),
                        'rendered provenance number differs from its source')
            covered.append((start, end))
        for start, end, value in numbers(text):
            require(any(start >= a and end <= b for a, b in covered), f'unbound reply number {value}')
        return
    allowed = []
    states = [state] + ([before] if before is not None else [])
    for view in states:
        for day in view['days'].values():
            for item in day['items']:
                allowed.extend(numeric_values({k: item.get(k) for k in ('macros', 'portion_g', 'volume_ml', 'metrics')}))
                allowed.extend(n for _, _, n in numbers(item['item']))
            allowed.extend(numeric_values(day['snapshot']))
        allowed.extend(numeric_values(view['goals']['goals']))
    for path in options.get('number_sources', []):
        found = False
        for view in states:
            try:
                source = at(view, path)
            except (CheckError, KeyError):
                continue
            allowed.extend(numeric_values(source))
            found = True
        require(found, 'stored source path missing: ' + path)
    # Never use raw model answers, free text, execution counters or IDs as sources.
    for b in entry.get('blocks', []):
        if b.get('type') in ('preview', 'comparison', 'plan', 'widget', 'goals_proposal'):
            for key in ('data', 'items', 'totals', 'document', 'targets', 'values'):
                allowed.extend(numeric_values(b.get(key)))
    for plan in ((artifacts or {}).get('receipt') or {}).get('plans') or []:
        for key in ('items', 'totals', 'goals', 'budgets'):
            allowed.extend(numeric_values(plan.get(key)))
    for _, _, value in numbers(text):
        require(any(rendered_number(value, n, options.get('tolerance', 0.11)) for n in allowed),
                f'reply number {value} has no stored source')


EXPECT_KEYS = {'nothing_written', 'items', 'days', 'unchanged_days', 'goals', 'goals_revision',
               'goals_targets', 'other_targets', 'proposal', 'no_proposal', 'confirm', 'workouts',
               'weights', 'account', 'metadata', 'reply', 'model_calls', 'model_calls_exact',
               'status', 'http_status', 'restore_seed', 'replay_of', 'welcome_count', 'paths',
               'week_unchanged', 'proposal_changed', 'no_energy', 'consumed_plan_from', 'moved_seed_except'}
STATE_KEYS = EXPECT_KEYS - {'reply', 'model_calls', 'model_calls_exact', 'status', 'http_status'}


def validate_expect(expect):
    require(isinstance(expect, dict) and bool(expect), 'missing expectation')
    require(not (set(expect) - EXPECT_KEYS), 'unknown expectations: ' + str(set(expect) - EXPECT_KEYS))
    require(bool(set(expect) & STATE_KEYS), 'expectation must check state')
    for key in ('items', 'goals', 'goals_revision'):
        if key in expect:
            require(expect[key] in ('unchanged', 'changed', 'empty'), 'invalid ' + key + ' expectation')
    if 'reply' in expect:
        r = expect['reply']
        require(isinstance(r, dict) and r.get('nonempty') is True and r.get('provenance') is True,
                'reply requires nonempty and provenance')
        require(isinstance(r.get('max_words'), int) and r['max_words'] > 0, 'reply needs max_words')
        require(not set(r) - {'nonempty', 'provenance', 'max_words', 'allow_minor', 'tolerance', 'number_sources', 'sources', 'forbidden_missing'},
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
    if expect.get('nothing_written'):
        require(food_state(before) == food_state(after), 'food changed')
        for key in ('goals', 'weights', 'workouts', 'metadata', 'plans', 'account'):
            require(before.get(key) == after.get(key), key + ' changed')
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
        targets(p['document'], expect['proposal'].get('targets', []))
        if 'document' in expect['proposal']:
            subset(p['document'], expect['proposal']['document'])
        pending = after['metadata'].get('consumer.goal_proposal/1')
        require(pending is not None and pending.get('proposal_id') == p['proposal_id'], 'proposal not pending in storage')
        require(pending.get('document') == p['document'], 'pending proposal document differs')
    if expect.get('no_proposal'):
        require(not any(b['type'] == 'goals_proposal' for b in entry.get('blocks', [])), 'unexpected proposal')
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
        require(seed is not None and food_state(seed) == food_state(after), 'undo did not restore seeded items')
    if 'moved_seed_except' in expect:
        import json
        def signatures(items):
            return sorted(json.dumps({k: i.get(k) for k in ('item', 'kind', 'portion_g', 'volume_ml', 'macros')}, sort_keys=True) for i in items)
        keep = expect['moved_seed_except']
        original = seed['days']['today']['items']
        require(signatures(after['days']['today']['items']) == signatures([i for i in original if i['item'] in keep]), 'retained foods differ from seed')
        require(signatures(after['days']['yesterday']['items']) == signatures([i for i in original if i['item'] not in keep]), 'moved foods differ from seed')
    if expect.get('week_unchanged'):
        for metric in ('kcal', 'protein_g'):
            require(close(sum(totals(x).get(metric, 0) for x in before['days'].values()),
                          sum(totals(x).get(metric, 0) for x in after['days'].values())), 'observed week total changed')
    if 'replay_of' in expect:
        prior = history[expect['replay_of']]['entry']
        for field in ('entry_id', 'blocks'):
            require(entry.get(field) == prior.get(field), 'replay changed ' + field)
    if 'proposal_changed' in expect:
        prior = block(history[expect['proposal_changed']]['entry'], 'goals_proposal')
        require(block(entry, 'goals_proposal')['proposal_id'] != prior['proposal_id'], 'proposal was not replaced')
    if 'welcome_count' in expect:
        onboarding = after['metadata'].get('consumer.onboarding/1') or {}
        require(bool(onboarding.get('welcome_turn_id')), 'welcome metadata missing')
        matches = [x for x in after['feed']['items'] if x.get('entry_id') == onboarding['welcome_turn_id'] and x.get('role') == 'assistant']
        require(len(matches) == expect['welcome_count'], 'welcome feed count')
    if 'consumed_plan_from' in expect:
        previous = history[expect['consumed_plan_from']]['artifacts']['plans']
        require(len(previous) == 1, 'expected one frozen plan')
        plan = previous[0]
        stored = next((p for p in after['plans'] if p['id'] == plan['id']), None)
        require(stored is not None and stored['consumed_at'], 'plan was not consumed')
        for wanted in plan['items']:
            matches = [i for i in after['days']['today']['items'] if i['item'] == wanted['item']]
            require(len(matches) == 1, 'planned food missing or duplicated')
            actual = matches[0]
            for key in ('portion_g', 'volume_ml', 'kcal', 'protein_g', 'carbs_g', 'net_carbs_g', 'fat_g', 'fiber_g'):
                if key in wanted:
                    value = actual.get(key) if key in ('portion_g', 'volume_ml') else actual['macros'].get(key)
                    require(value == wanted[key], 'plan consumption changed frozen ' + key)
    if expect.get('no_energy'):
        docs = [after['goals']['goals']]
        docs += [b.get('document') for b in entry.get('blocks', []) if b['type'] == 'goals_proposal']
        for doc in docs:
            require(not doc or (not doc.get('energy') and all(t['metric'] != 'kcal' for t in doc.get('targets', []))), 'energy present for restricted account')
    if 'reply' in expect:
        options, text = expect['reply'], reply_text(entry)
        for ask in ((artifacts or {}).get('receipt') or {}).get('ask') or []:
            require(not set(ask.get('missing', [])) & set(options.get('forbidden_missing', [])),
                    'irrelevant clarification fields: ' + ', '.join(ask.get('missing', [])))
        questions = [b.get('question', '') for b in entry.get('blocks', [])
                     if b.get('type') in ('question', 'confirm')]
        visible = '\n'.join([text] + questions)
        require(bool(visible.strip()), 'empty reply')
        require(len(visible.split()) <= options['max_words'], 'reply word limit exceeded')
        lines = [line.strip() for line in text.splitlines()]
        for line in fallbacks['forbidden']:
            require(line not in lines and line not in text, 'known fallback reply')
        minor = fallbacks.get('minor')
        if minor and minor in text:
            require(options.get('allow_minor') is True, 'unexpected fixed under-18 reply')
            text = text.replace(minor, '')
        check_numbers(text, entry, after, options, before, artifacts)
        # Confirmation prose is code-owned. Its quantities must still have sources.
        if questions:
            question_options = dict(options)
            question_entry = dict(entry)
            question_entry.pop('reply_provenance', None)
            question_before = copy.deepcopy(before)
            times = []
            for day in before['days'].values():
                for item in day['items']:
                    stamp = item.get('eaten_at', '')
                    if 'T' in stamp:
                        instant = dt.datetime.fromisoformat(stamp.replace('Z', '+00:00'))
                        local_time = (artifacts or {}).get('client_local_time')
                        if local_time:
                            instant = instant.astimezone(dt.datetime.fromisoformat(local_time).tzinfo)
                        times.extend((instant.hour, instant.minute))
            question_before['_clock_values'] = times
            question_options['number_sources'] = options.get('number_sources', []) + ['_clock_values']
            check_numbers('\n'.join(questions), question_entry, after, question_options, question_before, artifacts)
