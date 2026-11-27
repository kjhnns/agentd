"""Independent C10 reference resolution and neutral formatting."""
import datetime as dt
import json
import re
import unicodedata
from decimal import Decimal, ROUND_HALF_UP


def need(condition, message):
    from assertions import require
    require(condition, message)


def missing(message):
    from assertions import EvidenceError
    raise EvidenceError(message)


def pointer(value, path):
    need(path.startswith('/'), 'binding must use a JSON Pointer')
    for part in path[1:].split('/'):
        part = part.replace('~1', '/').replace('~0', '~')
        value = value[int(part)] if isinstance(value, list) else value[part]
    return value


def unit(metric, doc):
    if metric.startswith('x_'):
        for m in (doc or {}).get('metrics', []):
            if m['id'] == metric:
                return m['unit']
        missing('unknown custom metric unit: ' + metric)
    if metric == 'kcal':
        return 'kcal'
    for suffix in ('mg', 'ml', 'kg', 'cm', 'g'):
        if metric.endswith('_' + suffix):
            return suffix
    for m in (doc or {}).get('metrics', []):
        if m['id'] == metric:
            return m['unit']
    missing('unknown metric unit: ' + metric)


def format_value(value, symbol, *, formatter='quantity', custom=False, profile_field=None):
    if value is None or (profile_field == 'sex' and value == ''):
        return '?'
    if formatter in ('text', 'date', 'input'):
        if formatter == 'date':
            need(dt.date.fromisoformat(value).isoformat() == value, 'non ISO date')
        return value
    integer = formatter == 'integer' or profile_field in ('age_years', 'training_minutes_week')
    suffix = '' if symbol in ('', 'count', 'servings', 'years') or formatter == 'integer' else ' ' + symbol
    def number(v):
        d = Decimal(str(v))
        places = Decimal('1') if symbol == 'kcal' or integer else Decimal('0.1')
        if custom and 0 < abs(d) < 1:
            places = Decimal(1).scaleb(d.adjusted()-1)
        s = format(d.quantize(places, rounding=ROUND_HALF_UP), 'f')
        if '.' in s:
            s = s.rstrip('0').rstrip('.')
        return '0' if s == '-0' else s
    if isinstance(value, list):
        need(len(value) == 2, 'range needs two bounds')
        return number(value[0]) + (('-' + number(value[1])) if value[0] != value[1] else '') + suffix
    return number(value) + suffix


def facts(state):
    doc = state.get('goals', {}).get('goals') or {}
    result = dict(doc.get('profile') or {})
    metadata = state.get('metadata', {})
    safety = metadata.get('consumer.goal_safety/1') or {}
    result.update({k: v for k, v in (safety.get('basis') or {}).items() if v is not None})
    result.update((metadata.get('consumer.goal_draft/1') or {}).get('facts') or {})
    if 'age_years' not in result and result.get('birth_year'):
        date = state['days']['today'].get('date') or state['days']['today']['snapshot'].get('date')
        if date:
            result['age_years'] = int(date[:4])-result['birth_year']
    weights = state.get('weights', [])
    if weights and 'weight_kg' not in result:
        result['weight_kg'] = sorted(weights, key=lambda w: w.get('date', ''))[-1]['kg']
    return result


def basis(f):
    bmr = tdee = None
    if all(f.get(k) is not None for k in ('age_years', 'height_cm', 'weight_kg', 'sex')):
        bmr = 10*f['weight_kg'] + 6.25*f['height_cm'] - 5*f['age_years'] + {'male': 5, 'female': -161, '': -78}[f['sex']]
        if f.get('activity') in ('sedentary', 'light', 'moderate', 'high'):
            tdee = bmr * {'sedentary': 1.2, 'light': 1.375, 'moderate': 1.55, 'high': 1.725}[f['activity']]
    return {'bmr': bmr, 'tdee': tdee, 'floor': max(1200, bmr or 0, .75*(tdee or 0))}


def target_key(t):
    threshold = (t.get('when') or {}).get('workout_minutes_min')
    return t['metric'] + '_' + (t.get('period') or 'day') + '_' + ('w'+str(threshold) if threshold else 'none')


def evaluated(t, doc, state):
    v = t['value']
    if v.get('abs') is not None:
        return v['abs']
    if v.get('per_kg') is not None:
        profile = doc.get('profile') or {}
        observations = sorted(state.get('weights', []), key=lambda w: w.get('date', ''))
        measured = observations[-1]['kg'] if observations else None
        if t['metric'] == 'kcal':
            weight = measured or profile.get('reference_weight_kg')
        else:
            weight = profile.get('reference_weight_kg') or measured or profile.get('weight_kg')
        value = weight*v['per_kg'] if weight else None
    else:
        block = doc.get('energy') or {}
        energy = block.get('baseline_kcal')
        if energy is not None and block.get('mode') == 'baseline_plus_workouts':
            energy += sum(w['kcal'] for w in state.get('workouts', []))
        if energy is None:
            return None
        if v.get('per_1000kcal') is not None:
            value = v['per_1000kcal']*energy/1000
        elif v.get('energy_frac') is not None:
            factors = {'protein_g': 4, 'carbs_g': 4, 'net_carbs_g': 4, 'sugar_g': 4,
                       'fat_g': 9, 'sat_fat_g': 9, 'alcohol_g': 7}
            need(t['metric'] in factors, 'energy fraction is invalid for metric: '+t['metric'])
            value = v['energy_frac']*energy/factors[t['metric']]
        elif v.get('of_energy') is not None:
            value = v['of_energy']*energy
        else:
            missing('unsupported target expression')
    return value*(7 if t.get('period') == 'week' else 1) if value is not None else None


def target_value(t, doc, state, field):
    value = evaluated(t, doc, state)
    if value is None:
        return None
    tolerance = t.get('tolerance', .1) if t['kind'] == 'range' else 0
    low, high = value*(1-tolerance), value*(1+tolerance)
    return {'value': value, 'low': low, 'high': high, 'range': [low, high]}[field]


def day_date(day):
    return day.get('date') or day.get('snapshot', {}).get('date')


def intake(state, period, metric):
    from assertions import totals
    if period in ('today', 'yesterday'):
        return totals(state['days'][period]).get(metric)
    today = day_date(state['days']['today'])
    if not today:
        missing('local date missing for weekly provenance')
    date = dt.date.fromisoformat(today)
    dates = {(date-dt.timedelta(days=n)).isoformat() for n in range(date.weekday()+1)}
    days = {day_date(d): d for d in state['days'].values()}
    need(dates <= days.keys(), 'incomplete week state')
    values = [totals(days[d]).get(metric) for d in dates]
    return sum(values) if all(x is not None for x in values) else None


def amount(item):
    item = (item or {}).get('food', item or {})
    first, second = ('volume_ml', 'portion_g') if item.get('kind') == 'drink' else ('portion_g', 'volume_ml')
    key = first if item.get(first) is not None else second
    return item.get(key), 'g' if key == 'portion_g' else 'ml'


def item_value(item, field, doc):
    item = item.get('food', item)
    if field == 'name':
        return item['item'], '', 'text'
    if field == 'amount':
        v, u = amount(item)
        return v, u, 'quantity'
    if field == 'water_ml':
        return item.get('volume_ml'), 'ml', 'quantity'
    metrics = dict(zip(('kcal','protein_g','carbs_g','fat_g','sat_fat_g','net_carbs_g','fiber_g','sugar_g','caffeine_mg','alcohol_g'), item.get('nutrients', [])))
    metrics.update(item.get('macros') or {})
    metrics.update(item.get('custom') or item.get('metrics') or {})
    return metrics.get(field, item.get(field)), unit(field, doc), 'quantity'


def api_item(state, identity):
    matches = [i for d in state['days'].values() for i in d['items']
               if i.get('item_id', i.get('row_key')) == identity['item_id']
               and day_date(d) == identity['date']]
    need(len(matches) == 1, 'receipt item is not in independently read API state')
    return matches[0]


def plan_total(plan, metric, doc):
    if 'items' not in plan:
        missing('frozen plan items missing')
    values = [item_value(i, metric, doc)[0] for i in plan['items']]
    if metric == 'water_ml':
        values = [(i.get('food', i)).get('volume_ml') or 0 for i in plan['items']]
    unknown = sum(v is None for v in values)
    known = sum(v for v in values if v is not None)
    totals = plan['totals']
    from assertions import close
    need(totals['unknown'][metric] == unknown and close(totals['values'][metric], known),
         'plan totals differ from frozen items: '+metric)
    return None if unknown else known


def resolve(key, before, after, receipt):
    parts = key.split('.')
    doc = before['goals']['goals'] or {}
    final = before if receipt.get('outcome') in ('failed', 'refused', 'restricted') else after
    namespace = parts[0]
    if namespace in ('today', 'yesterday', 'week') and len(parts) == 3 and parts[1] == 'total':
        return intake(final, namespace, parts[2]), unit(parts[2], doc), 'quantity'
    if namespace in ('target', 'proposal'):
        field = parts[2]
        if namespace == 'proposal':
            snapshots = receipt.get('proposals', {}).get('snapshots', [])
            pending = after.get('metadata', {}).get('consumer.goal_proposal/1')
            documents = [p['document'] for p in snapshots if p.get('state') == 'pending']
            if not documents and pending:
                documents = [pending['document']]
            need(len(documents) == 1, 'proposal source missing or ambiguous')
            doc = documents[0]
        candidates = [t for t in doc.get('targets', []) if target_key(t) == parts[1]]
        if not candidates:
            minutes = sum(w.get('minutes', 0) for w in before.get('workouts', []))
            candidates = [t for t in doc.get('targets', []) if t['metric'] == parts[1] and t.get('period','day') == 'day' and (t.get('when') or {}).get('workout_minutes_min',0) <= minutes]
            if candidates:
                threshold = max((t.get('when') or {}).get('workout_minutes_min',0) for t in candidates)
                candidates = [t for t in candidates if (t.get('when') or {}).get('workout_minutes_min',0) == threshold]
        need(len(candidates) == 1, 'target source missing or ambiguous: ' + key)
        t = candidates[0]
        value = target_value(t, doc, before, 'value' if field == 'remaining' else field)
        if field == 'remaining':
            consumed = intake(final, 'week' if t.get('period') == 'week' else 'today', t['metric'])
            value = value-consumed if value is not None and consumed is not None else None
        return value, unit(t['metric'], doc), 'target'
    if namespace == 'goal_basis':
        return basis(facts(final))[parts[1]], 'kcal', 'quantity'
    if namespace == 'profile':
        field = parts[1]
        symbol = {'age_years':'years', 'height_cm':'cm', 'weight_kg':'kg', 'reference_weight_kg':'kg', 'training_minutes_week':'min'}.get(field, '')
        return facts(final).get(field), symbol, 'profile' if symbol else 'text'
    if namespace == 'plan':
        plans = [p for p in receipt.get('plans', []) if parts[1] in (p.get('op_id'), p.get('id'))]
        need(len(plans) == 1, 'plan reference source absent')
        return plan_total(plans[0], parts[2], doc), unit(parts[2], doc), 'quantity'
    if namespace == 'change':
        changes = [c for c in receipt['food']['changes'] if c['op_id'] == parts[1]]
        need(bool(changes), 'change reference has no food selection')
        field = parts[2]
        if field == 'count':
            ids = {(c.get('before') or c['after'])['item_id'] for c in changes}
            return len(ids), '', 'integer'
        if field == 'date':
            dates = {(c.get('after') or c['before'])['date'] for c in changes}
            need(len(dates) == 1, 'ambiguous change date')
            return dates.pop(), '', 'date'
        need(len(changes) == 1, 'amount reference selects multiple items')
        selected = changes[0][field]
        v, u = amount(selected or changes[0]['before'] or changes[0]['after'])
        if selected is None:
            v = None
        return v, u, 'quantity'
    if namespace == 'item':
        alias = parts[1]
        originals = sorted([i for d in before['days'].values() for i in d['items']], key=lambda i: (i.get('date', i.get('eaten_at', '')[:10]), i.get('eaten_at', ''), i.get('item_id', i.get('row_key', ''))))
        if re.fullmatch('i[1-9][0-9]*', alias):
            index = int(alias[1:])-1
            need(index < len(originals), 'item alias absent')
            original = originals[index]
            identity = original.get('item_id', original.get('row_key'))
            for change in receipt.get('food', {}).get('changes', []):
                if (change.get('before') or {}).get('item_id') == identity:
                    need(change.get('after') is not None, 'reference names a removed item')
                    identity = change['after']['item_id']
            matches = [i for d in final['days'].values() for i in d['items'] if i.get('item_id', i.get('row_key')) == identity]
            need(len(matches) == 1, 'item removed or ambiguous')
            return item_value(matches[0], parts[2], doc)
        op, _, index = alias.rpartition('_')
        changes = [c['after'] for c in receipt['food']['changes'] if c['op_id'] == op and c['kind'] == 'add']
        if op.startswith('p_'):
            plans = [p for p in receipt['plans'] if p['op_id'] == op[2:]]
            changes = plans[0]['items'] if len(plans) == 1 else []
        need(index.isdigit() and 0 < int(index) <= len(changes), 'new item alias absent')
        item = changes[int(index)-1]
        if not op.startswith('p_'):
            item = api_item(final, item)
        return item_value(item, parts[2], doc)
    if namespace == 'input':
        tokens = []
        for source in ('text', 'transcript'):
            text = receipt['input'].get(source) or ''
            tokens.extend(m.group() for m in re.finditer(r'[+-]?\d+(?:[.,]\d+)?(?:\s*(?:minutes|hours|years|kcal|mg|ml|kg|cm|min|g|h|%)(?!\w))?', text, re.I))
        n = int(parts[1][1:])-1
        need(0 <= n < len(tokens), 'input token absent')
        token = tokens[n]
        match = re.search(r'[^\d\s+.,-]+\s*$', token)
        return token, match.group().strip().lower() if match else '', 'input'
    missing('independent reference resolver missing: ' + key)


def check(text, spans, before, after, receipt):
    need(isinstance(spans, list), 'provenance must be a list')
    covered, last = set(), 0
    bindings = receipt.get('reference_bindings')
    if bindings is None:
        missing('receipt reference bindings missing')
    validate_receipt_state(before, after, receipt)
    for span in spans:
        start, end, key = span['start'], span['end'], span['reference']
        need(type(start) is int and type(end) is int and last <= start < end <= len(text), 'invalid scalar provenance offsets')
        need(not any(0xD800 <= ord(c) <= 0xDFFF for c in text), 'unpaired surrogate')
        candidates = [b for b in bindings if b['reference'] == key]
        need(len(candidates) == 1, 'reference needs exactly one binding: ' + key)
        binding = candidates[0]
        expected_state = 'before' if (key.startswith('target.') and not key.endswith('.remaining')) or key.startswith('input.') else 'receipt'
        need(binding['state'] == expected_state, 'incorrect reference source state')
        validate_binding_path(key, binding, before, receipt)
        source = pointer(receipt, binding['source_path'])
        value, symbol, formatter = resolve(key, before, after, receipt)
        need(source == value == binding['raw_value'] == span['raw_value'], 'reference differs from independent source: ' + key)
        need(symbol == binding['unit'] == span['unit'], 'reference unit differs: ' + key)
        need(span['formatter_version'] == 'fuel.format/1', 'unknown formatter')
        need(span['source_revision'] == binding['source_revision'] and re.fullmatch('[0-9a-f]{64}', span['source_revision']), 'source revision missing or mismatched')
        if key.startswith('target.'):
            need(span['source_revision'] == before['goals']['revision'], 'stale goals provenance revision')
        if binding['source_path'].startswith('/safety/facts/'):
            fact = pointer(receipt, binding['source_path'].rsplit('/', 1)[0])
            need(fact['reference'] == key and fact['unit'] == symbol and fact['source_revision'] == span['source_revision'], 'wrong frozen fact binding')
        rendered = format_value(value, symbol, formatter=formatter, custom='.x_' in key,
                                profile_field=key.split('.')[1] if key.startswith('profile.') else None)
        need(text[start:end] == rendered, 'rendered reference differs from fuel.format/1: ' + key)
        covered.update(range(start, end))
        last = end
    need(all(i in covered or unicodedata.category(c) not in ('Nd', 'Nl', 'No') for i,c in enumerate(text)), 'unbound numeric literal in model text')


def validate_receipt_state(before, after, receipt):
    from assertions import totals, close
    for row in receipt.get('food', {}).get('days', []):
        for side, state in (('before', before), ('after', after)):
            matches = [day for day in state['days'].values() if day_date(day) == row['date']]
            if len(matches) != 1:
                missing('independent day read unavailable: '+row['date'])
            expected = totals(matches[0])
            for metric, value in row[side]['values'].items():
                actual = None if row[side]['unknown'].get(metric) else value
                need((actual is None and expected.get(metric) is None) or close(actual, expected.get(metric, float('nan')), .11), 'receipt day differs from API state: '+metric)
    for change in receipt.get('food', {}).get('changes', []):
        for side, state in (('before', before), ('after', after)):
            item = change.get(side)
            if item is None:
                continue
            current = api_item(state, item)
            doc = before['goals']['goals'] or {}
            fields = {'name','amount','kcal','protein_g','carbs_g','fat_g','sat_fat_g','net_carbs_g','fiber_g','sugar_g','caffeine_mg','alcohol_g','water_ml'}
            fields.update(m['id'] for m in doc.get('metrics', []))
            fields.update((item.get('food', item)).get('custom', {}))
            fields.update((current.get('food', current)).get('custom', {}))
            for field in fields:
                want = item_value(item, field, before['goals']['goals'] or {})[0]
                got = item_value(current, field, before['goals']['goals'] or {})[0]
                need(want == got or (isinstance(want,(int,float)) and isinstance(got,(int,float)) and close(want,got,.11)), 'receipt item differs from API state: '+field)


def validate_binding_path(key, binding, before, receipt):
    path = binding['source_path']
    if re.fullmatch(r'/safety/facts/\d+/value', path):
        return
    parts = key.split('.')
    if parts[0] in ('today', 'yesterday'):
        match = re.fullmatch(r'/food/days/(\d+)/(before|after)/values/([^/]+)', path)
        need(match is not None, 'day reference bound to another namespace')
        index, side, metric = match.groups()
        need(metric == parts[2], 'day reference bound to another nutrient')
        need(receipt['food']['days'][int(index)]['date'] == day_date(before['days'][parts[0]]), 'day reference bound to another date')
        need(side == ('before' if receipt['outcome'] in ('failed','refused','restricted') else 'after'), 'day reference bound to wrong side')
        return
    if parts[0] in ('item', 'change'):
        match = re.fullmatch(r'/food/changes/(\d+)/(before|after)(/.*)', path)
        need(match is not None, 'item/change reference bound to another namespace')
        index, side, field_path = match.groups()
        change = receipt['food']['changes'][int(index)]
        item = change[side]
        need(item is not None, 'binding names an absent item side')
        field = parts[2]
        if parts[0] == 'change':
            need(change['op_id'] == parts[1], 'change bound to a different operation')
            if field == 'date':
                need(field_path == '/date' and side == ('before' if change['kind'] == 'remove' else 'after'), 'change date bound to wrong field')
                return
            need(field in ('before','after') and field == side, 'change bound to wrong side')
            field = 'amount'
        else:
            alias = parts[1]
            if re.fullmatch(r'i[1-9][0-9]*', alias):
                originals = sorted([i for d in before['days'].values() for i in d['items']], key=lambda i: (i.get('date',i.get('eaten_at','')[:10]),i.get('eaten_at',''),i.get('item_id',i.get('row_key',''))))
                original = originals[int(alias[1:])-1]
                need(item['item_id'] == original.get('item_id',original.get('row_key')), 'existing alias bound to another item')
            else:
                op, _, ordinal = alias.rpartition('_')
                selected = [c for c in receipt['food']['changes'] if c['kind'] == 'add' and c['op_id'] == op]
                need(ordinal.isdigit() and int(ordinal)>0 and int(ordinal)<=len(selected) and change == selected[int(ordinal)-1] and side == 'after', 'new alias bound to another item')
        if field == 'name':
            expected = '/food/item'
        elif field == 'amount':
            _, symbol = amount(item)
            expected = '/food/'+('portion_g' if symbol == 'g' else 'volume_ml')
        elif field == 'water_ml':
            expected = '/food/volume_ml'
        elif field.startswith('x_'):
            expected = '/food/custom/'+field
        else:
            metrics = ('kcal','protein_g','carbs_g','fat_g','sat_fat_g','net_carbs_g','fiber_g','sugar_g','caffeine_mg','alcohol_g')
            need(field in metrics, 'unknown item metric')
            expected = '/food/nutrients/'+str(metrics.index(field))
        need(field_path == expected, 'item reference bound to another field')
        return
    need(False, 'reference requires its own frozen safety fact')
